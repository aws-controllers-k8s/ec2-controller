package route_table

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestCustomerPreCompare(t *testing.T) {
	type Routes []*svcapitypes.CreateRouteInput

	peeringRoute := func(pcxID string, cidr string) *svcapitypes.CreateRouteInput {
		return &svcapitypes.CreateRouteInput{
			DestinationCIDRBlock:   aws.String(cidr),
			VPCPeeringConnectionID: aws.String(pcxID),
		}
	}

	createRouteTableTestResource := func(routes []*svcapitypes.CreateRouteInput) *resource {
		return &resource{
			ko: &svcapitypes.RouteTable{
				Spec: svcapitypes.RouteTableSpec{
					Routes: routes,
				},
			},
		}
	}

	assertRoutesIdentical := func(t *testing.T, a, b []*svcapitypes.CreateRouteInput) {
		assert.Len(t, a, len(b))
		for i := range a {
			assert.EqualValues(t, a[i], b[i])
		}
	}

	tt := []struct {
		id            string
		desiredRoutes Routes
		latestRoutes  Routes
		toAdd         Routes
		toDelete      Routes
	}{
		{"all identical",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			nil, nil,
		},
		{"add route",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			nil,
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			nil,
		},
		{"delete route",
			nil,
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			nil,
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
		},
		{"keep one delete one",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.1.0/24"), peeringRoute("pcx-123", "172.30.2.0/24")},
			nil,
			Routes{peeringRoute("pcx-123", "172.30.2.0/24")},
		},
		{"keep one add one",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24"), peeringRoute("pcx-123", "172.30.2.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.2.0/24")},
			nil,
		},
		{"keep one add one delete one",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24"), peeringRoute("pcx-123", "172.30.2.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.1.0/24"), peeringRoute("pcx-123", "172.30.3.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.2.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.3.0/24")},
		},
	}

	for _, tti := range tt {
		t.Run(tti.id, func(t *testing.T) {
			delta := ackcompare.NewDelta()
			a := createRouteTableTestResource(tti.desiredRoutes)
			b := createRouteTableTestResource(tti.latestRoutes)
			customPreCompare(delta, a, b)
			if len(tti.toAdd) == 0 && len(tti.toDelete) == 0 {
				assert.Equal(t, 0, len(delta.Differences))
			} else {
				diff := delta.Differences[0]
				diffA := diff.A.([]*svcapitypes.CreateRouteInput)
				diffB := diff.B.([]*svcapitypes.CreateRouteInput)
				assert.True(t, diff.Path.Contains("Spec.Routes"))
				assert.ElementsMatch(t, tti.desiredRoutes, diffA)
				assert.ElementsMatch(t, tti.latestRoutes, diffB)

				// Check the different routes are identified correctly
				toAdd, toDelete := getRoutesDifference(tti.desiredRoutes, tti.latestRoutes)
				assertRoutesIdentical(t, tti.toAdd, toAdd)
				assertRoutesIdentical(t, tti.toDelete, toDelete)
			}
		})
	}
}

const localRouteXML = `<item><destinationCidrBlock>10.0.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId><origin>CreateRouteTable</origin></item>`

// stubEC2 returns a resource manager whose EC2 client talks to a stub. The stub
// accepts every change, but its route table only ever has the local route, and
// pl-aws is a prefix list that AWS owns.
func stubEC2(t *testing.T) *resourceManager {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		action := form.Get("Action")
		table := `<routeTableId>rtb-1</routeTableId><vpcId>vpc-1</vpcId><routeSet>` + localRouteXML + `</routeSet>`
		content := map[string]string{
			"CreateRouteTable":           `<routeTable>` + table + `</routeTable>`,
			"DescribeRouteTables":        `<routeTableSet><item>` + table + `</item></routeTableSet>`,
			"DescribeManagedPrefixLists": `<prefixListSet><item><prefixListId>pl-aws</prefixListId><ownerId>AWS</ownerId></item></prefixListSet>`,
		}[action]
		_, _ = io.WriteString(w, `<`+action+`Response>`+content+`</`+action+`Response>`)
	}))
	t.Cleanup(srv.Close)
	return &resourceManager{
		sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
		metrics: ackmetrics.NewMetrics("ec2"),
	}
}

func routeTable(routes ...*svcapitypes.CreateRouteInput) *resource {
	return &resource{ko: &svcapitypes.RouteTable{
		Spec:   svcapitypes.RouteTableSpec{VPCID: aws.String("vpc-1"), Routes: routes},
		Status: svcapitypes.RouteTableStatus{RouteTableID: aws.String("rtb-1")},
	}}
}

// assertRoutesChanged checks that r is marked as not synced if changed is true,
// and otherwise has no ACK.ResourceSynced condition, so the runtime sets it.
func assertRoutesChanged(t *testing.T, r *resource, changed bool) {
	t.Helper()
	synced := ackcondition.Synced(r)
	if !changed {
		assert.Nil(t, synced)
		return
	}
	require.NotNil(t, synced)
	assert.Equal(t, corev1.ConditionFalse, synced.Status)
	require.NotNil(t, synced.Reason)
	assert.Equal(t, "RoutesChanged", *synced.Reason)
	assert.Equal(t, routesChangedMessage, *synced.Message)
}

// After a create, the runtime reads the route table with what sdkCreate
// returned, and takes the status, with the conditions, from that read.
func TestCreate_NotSyncedAfterRoutesChange(t *testing.T) {
	igwRoute := &svcapitypes.CreateRouteInput{DestinationCIDRBlock: aws.String("0.0.0.0/0"), GatewayID: aws.String("igw-1")}
	localRoute := &svcapitypes.CreateRouteInput{DestinationCIDRBlock: aws.String("10.0.0.0/16"), GatewayID: aws.String("local")}
	for _, tc := range []struct {
		name    string
		desired *resource
		changed bool
	}{
		{"no routes", routeTable(), false},
		{"only the local route", routeTable(localRoute), false},
		{"a route", routeTable(igwRoute), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm := stubEC2(t)
			created, err := rm.sdkCreate(context.Background(), tc.desired)
			require.NoError(t, err)
			observed, err := rm.sdkFind(context.Background(), created)
			require.NoError(t, err)
			assertRoutesChanged(t, observed, tc.changed)
		})
	}
}

func TestUpdate_NotSyncedAfterRoutesChange(t *testing.T) {
	igwRoute := &svcapitypes.CreateRouteInput{DestinationCIDRBlock: aws.String("0.0.0.0/0"), GatewayID: aws.String("igw-1")}
	// The route that a gateway VPC endpoint adds. The spec does not have it, so
	// the delta always does.
	awsRoute := &svcapitypes.CreateRouteInput{DestinationPrefixListID: aws.String("pl-aws"), VPCEndpointID: aws.String("vpce-1")}
	for _, tc := range []struct {
		name            string
		desired, latest *resource
		changed         bool
	}{
		{"added", routeTable(igwRoute), routeTable(), true},
		{"deleted", routeTable(), routeTable(igwRoute), true},
		{"only a route that AWS manages", routeTable(igwRoute), routeTable(igwRoute, awsRoute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delta := ackcompare.NewDelta()
			customPreCompare(delta, tc.desired, tc.latest)
			require.True(t, delta.DifferentAt("Spec.Routes"))
			updated, err := stubEC2(t).customUpdateRouteTable(
				context.Background(), tc.desired, tc.latest, delta,
			)
			require.NoError(t, err)
			assertRoutesChanged(t, updated, tc.changed)
		})
	}
}

func TestSameRoute(t *testing.T) {
	type route = svcapitypes.CreateRouteInput
	cidr, igw := aws.String("10.1.0.0/16"), aws.String("igw-1")
	for _, tc := range []struct {
		name            string
		desired, latest *route
		want            bool
	}{
		{"equal", &route{DestinationCIDRBlock: cidr, GatewayID: igw}, &route{DestinationCIDRBlock: cidr, GatewayID: igw}, true},
		{"other target", &route{DestinationCIDRBlock: cidr, GatewayID: igw}, &route{DestinationCIDRBlock: cidr, NATGatewayID: aws.String("nat-1")}, false},
		{"not canonical CIDR block", &route{DestinationCIDRBlock: aws.String("10.1.2.3/16"), GatewayID: igw}, &route{DestinationCIDRBlock: cidr, GatewayID: igw}, true},
		{"other prefix length", &route{DestinationCIDRBlock: aws.String("10.1.0.0/17"), GatewayID: igw}, &route{DestinationCIDRBlock: cidr, GatewayID: igw}, false},
		{"not canonical IPv6 CIDR block", &route{DestinationIPv6CIDRBlock: aws.String("2001:DB8:0::1/48"), GatewayID: igw}, &route{DestinationIPv6CIDRBlock: aws.String("2001:db8::/48"), GatewayID: igw}, true},
		{"to an instance", &route{DestinationCIDRBlock: cidr, InstanceID: aws.String("i-1")}, &route{DestinationCIDRBlock: cidr, InstanceID: aws.String("i-1"), NetworkInterfaceID: aws.String("eni-1")}, true},
		{"to another instance", &route{DestinationCIDRBlock: cidr, InstanceID: aws.String("i-1")}, &route{DestinationCIDRBlock: cidr, InstanceID: aws.String("i-2"), NetworkInterfaceID: aws.String("eni-2")}, false},
		{"to a network interface", &route{DestinationCIDRBlock: cidr, NetworkInterfaceID: aws.String("eni-1")}, &route{DestinationCIDRBlock: cidr, InstanceID: aws.String("i-1"), NetworkInterfaceID: aws.String("eni-1")}, true},
		{"from an instance to a gateway", &route{DestinationCIDRBlock: cidr, GatewayID: igw}, &route{DestinationCIDRBlock: cidr, InstanceID: aws.String("i-1"), NetworkInterfaceID: aws.String("eni-1")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sameRoute(tc.desired, tc.latest))
		})
	}
}
