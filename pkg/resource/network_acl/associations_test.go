// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package network_acl

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

// fakeAssociations is an EC2 API that knows two network ACLs: acl-1, and the
// VPC's default, acl-default. Like EC2, it gives a subnet a new association
// ID when its network ACL is replaced, and the old ID stops working.
type fakeAssociations struct {
	acls     map[string]string // subnet ID to network ACL ID
	ids      map[string]string // association ID to subnet ID
	replaced int
}

func (f *fakeAssociations) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))

	switch form.Get("Action") {
	case "ReplaceNetworkAclAssociation":
		f.replaced++
		id := form.Get("AssociationId")
		subnet, ok := f.ids[id]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `<Response><Errors><Error><Code>InvalidAssociationID.NotFound</Code><Message>The association ID '%s' does not exist</Message></Error></Errors></Response>`, id)
			return
		}
		delete(f.ids, id)
		f.ids[id+"-new"] = subnet
		f.acls[subnet] = form.Get("NetworkAclId")
		fmt.Fprintf(w, `<ReplaceNetworkAclAssociationResponse><newAssociationId>%s-new</newAssociationId></ReplaceNetworkAclAssociationResponse>`, id)
	case "DescribeNetworkAcls":
		filters := map[string]string{}
		for i := 1; form.Has(fmt.Sprintf("Filter.%d.Name", i)); i++ {
			filters[form.Get(fmt.Sprintf("Filter.%d.Name", i))] = form.Get(fmt.Sprintf("Filter.%d.Value.1", i))
		}
		var items strings.Builder
		for _, acl := range []string{"acl-1", "acl-default"} {
			if filters["default"] == "true" && acl != "acl-default" {
				continue
			}
			if want, ok := filters["network-acl-id"]; ok && acl != want {
				continue
			}
			if subnet, ok := filters["association.subnet-id"]; ok && f.acls[subnet] != acl {
				continue
			}
			fmt.Fprintf(&items, `<item><networkAclId>%s</networkAclId><associationSet>`, acl)
			for id, subnet := range f.ids {
				if f.acls[subnet] == acl {
					fmt.Fprintf(&items, `<item><networkAclAssociationId>%s</networkAclAssociationId><networkAclId>%s</networkAclId><subnetId>%s</subnetId></item>`, id, acl, subnet)
				}
			}
			items.WriteString(`</associationSet></item>`)
		}
		fmt.Fprintf(w, `<DescribeNetworkAclsResponse><networkAclSet>%s</networkAclSet></DescribeNetworkAclsResponse>`, items.String())
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func TestSyncAssociation(t *testing.T) {
	aclWith := func(associations ...*svcapitypes.NetworkACLAssociation) *resource {
		return &resource{ko: &svcapitypes.NetworkACL{
			Spec:   svcapitypes.NetworkACLSpec{VPCID: aws.String("vpc-1"), Associations: associations},
			Status: svcapitypes.NetworkACLStatus{ID: aws.String("acl-1")},
		}}
	}
	bySubnet := func(subnetID string) *svcapitypes.NetworkACLAssociation {
		return &svcapitypes.NetworkACLAssociation{SubnetID: aws.String(subnetID)}
	}
	byID := func(id string) *svcapitypes.NetworkACLAssociation {
		return &svcapitypes.NetworkACLAssociation{NetworkACLAssociationID: aws.String(id)}
	}
	observed := func(id, subnetID string) *svcapitypes.NetworkACLAssociation {
		return &svcapitypes.NetworkACLAssociation{
			NetworkACLAssociationID: aws.String(id),
			NetworkACLID:            aws.String("acl-1"),
			SubnetID:                aws.String(subnetID),
		}
	}

	// acl-1 starts with subnet-a and subnet-b; subnet-c uses the default ACL.
	latest := aclWith(observed("aclassoc-a", "subnet-a"), observed("aclassoc-b", "subnet-b"))

	tests := []struct {
		name         string
		desired      *resource
		latest       *resource
		wantSubnets  []string
		wantReplaced int
	}{
		{"nothing changed", aclWith(bySubnet("subnet-a"), bySubnet("subnet-b")), latest, []string{"subnet-a", "subnet-b"}, 0},
		{"one removed", aclWith(bySubnet("subnet-b")), latest, []string{"subnet-b"}, 1},
		{"all removed", aclWith(), latest, nil, 2},
		{"network ACL deleted", nil, latest, nil, 2},
		{"one swapped for another", aclWith(bySubnet("subnet-a"), bySubnet("subnet-c")), latest, []string{"subnet-a", "subnet-c"}, 2},
		{"kept by association ID", aclWith(byID("aclassoc-a"), bySubnet("subnet-b")), latest, []string{"subnet-a", "subnet-b"}, 0},
		{"one removed, other kept by association ID", aclWith(byID("aclassoc-a")), latest, []string{"subnet-a"}, 1},
		{"removed with no association ID known", aclWith(bySubnet("subnet-b")), aclWith(bySubnet("subnet-a"), bySubnet("subnet-b")), []string{"subnet-b"}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeAssociations{
				acls: map[string]string{"subnet-a": "acl-1", "subnet-b": "acl-1", "subnet-c": "acl-default"},
				ids:  map[string]string{"aclassoc-a": "subnet-a", "aclassoc-b": "subnet-b", "aclassoc-c": "subnet-c"},
			}
			srv := httptest.NewServer(fake)
			defer srv.Close()
			rm := &resourceManager{
				sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
				metrics: ackmetrics.NewMetrics("ec2"),
			}

			err := rm.syncAssociation(context.Background(), tt.desired, tt.latest)

			require.NoError(t, err)
			var subnets []string
			for subnet, acl := range fake.acls {
				if acl == "acl-1" {
					subnets = append(subnets, subnet)
				}
			}
			assert.ElementsMatch(t, tt.wantSubnets, subnets)
			assert.Equal(t, tt.wantReplaced, fake.replaced, "ReplaceNetworkAclAssociation calls")
		})
	}
}
