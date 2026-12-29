package vpc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

func TestCustomUpdateVPCPropagatesCIDRBlockStatusChanges(t *testing.T) {
	desired := &resource{
		ko: &svcapitypes.VPC{
			Spec: svcapitypes.VPCSpec{
				CIDRBlocks: []*string{aws.String("10.0.0.0/16")},
			},
		},
	}
	latest := &resource{
		ko: &svcapitypes.VPC{
			Spec: svcapitypes.VPCSpec{
				CIDRBlocks: []*string{aws.String("10.0.0.0/16")},
			},
			Status: svcapitypes.VPCStatus{
				CIDRBlockAssociationSet: []*svcapitypes.VPCCIDRBlockAssociation{
					{CIDRBlock: aws.String("10.0.0.0/16")},
				},
				IPv6CIDRBlockAssociationSet: []*svcapitypes.VPCIPv6CIDRBlockAssociation{
					{IPv6CIDRBlock: aws.String("2600:1f18::/56")},
				},
			},
		},
	}

	rm := &resourceManager{}
	delta := ackcompare.NewDelta()

	updated, err := rm.customUpdateVPC(context.Background(), desired, latest, delta)
	require.NoError(t, err)
	assert.Equal(t, latest.ko.Status.CIDRBlockAssociationSet, updated.ko.Status.CIDRBlockAssociationSet)
	assert.Equal(t, latest.ko.Status.IPv6CIDRBlockAssociationSet, updated.ko.Status.IPv6CIDRBlockAssociationSet)
}

// stubEC2 returns a resource manager whose EC2 client talks to a stub VPC with
// the given CIDR block associations, written as "id cidr state", and the calls
// that changed them.
func stubEC2(t *testing.T, associations ...string) (*resourceManager, *[]string) {
	calls := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		switch action := form.Get("Action"); action {
		case "DescribeVpcs":
			items := ""
			for _, association := range associations {
				f := strings.Fields(association)
				items += fmt.Sprintf(`<item><associationId>%s</associationId><cidrBlock>%s</cidrBlock><cidrBlockState><state>%s</state></cidrBlockState></item>`, f[0], f[1], f[2])
			}
			fmt.Fprintf(w, `<DescribeVpcsResponse><vpcSet><item><vpcId>vpc-0123</vpcId><cidrBlockAssociationSet>%s</cidrBlockAssociationSet></item></vpcSet></DescribeVpcsResponse>`, items)
		case "DescribeVpcAttribute":
			fmt.Fprint(w, `<DescribeVpcAttributeResponse><enableDnsSupport><value>true</value></enableDnsSupport><enableDnsHostnames><value>false</value></enableDnsHostnames><enableNetworkAddressUsageMetrics><value>false</value></enableNetworkAddressUsageMetrics></DescribeVpcAttributeResponse>`)
		case "DescribeSecurityGroups":
			fmt.Fprint(w, `<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-0123</groupId></item></securityGroupInfo></DescribeSecurityGroupsResponse>`)
		case "AssociateVpcCidrBlock", "DisassociateVpcCidrBlock":
			*calls = append(*calls, action+" "+form.Get("CidrBlock")+form.Get("AssociationId"))
			fmt.Fprintf(w, `<%[1]sResponse></%[1]sResponse>`, action)
		default:
			fmt.Fprintf(w, `<%[1]sResponse></%[1]sResponse>`, action)
		}
	}))
	t.Cleanup(srv.Close)
	return &resourceManager{
		sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
		metrics: ackmetrics.NewMetrics("ec2"),
	}, calls
}

func TestRemovedCIDRBlocks(t *testing.T) {
	for _, tc := range []struct {
		name         string
		spec         []string
		associations []string
		wantCalls    []string
	}{
		{
			name:         "a removed block is not removed again",
			spec:         []string{"10.0.0.0/16"},
			associations: []string{"a-0 10.0.0.0/16 associated", "a-1 10.2.0.0/16 disassociated"},
		},
		{
			name:         "a removed block can be added back",
			spec:         []string{"10.0.0.0/16", "10.2.0.0/16"},
			associations: []string{"a-0 10.0.0.0/16 associated", "a-1 10.2.0.0/16 disassociated"},
			wantCalls:    []string{"AssociateVpcCidrBlock 10.2.0.0/16"},
		},
		{
			name:         "a block that was added back is not added again",
			spec:         []string{"10.0.0.0/16", "10.2.0.0/16"},
			associations: []string{"a-0 10.0.0.0/16 associated", "a-1 10.2.0.0/16 disassociated", "a-2 10.2.0.0/16 associated"},
		},
		{
			name:         "only the current association of a block is removed",
			spec:         []string{"10.0.0.0/16"},
			associations: []string{"a-0 10.0.0.0/16 associated", "a-1 10.2.0.0/16 disassociated", "a-2 10.2.0.0/16 associated"},
			wantCalls:    []string{"DisassociateVpcCidrBlock a-2"},
		},
		{
			name:         "a block that could not be added is tried again",
			spec:         []string{"10.0.0.0/16", "10.2.0.0/16"},
			associations: []string{"a-0 10.0.0.0/16 associated", "a-1 10.2.0.0/16 failed"},
			wantCalls:    []string{"AssociateVpcCidrBlock 10.2.0.0/16"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm, calls := stubEC2(t, tc.associations...)
			desired := &resource{ko: &svcapitypes.VPC{
				Spec:   svcapitypes.VPCSpec{CIDRBlocks: aws.StringSlice(tc.spec)},
				Status: svcapitypes.VPCStatus{VPCID: aws.String("vpc-0123")},
			}}

			latest, err := rm.sdkFind(context.Background(), desired)
			require.NoError(t, err)
			delta := newResourceDelta(desired, latest)
			_, err = rm.customUpdateVPC(context.Background(), desired, latest, delta)
			require.NoError(t, err)

			assert.Equal(t, len(tc.wantCalls) > 0, delta.DifferentAt("Spec.CIDRBlocks"))
			assert.Equal(t, tc.wantCalls, append([]string(nil), *calls...))
		})
	}
}
