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
	"testing"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

func TestNewResourceDelta_Associations(t *testing.T) {
	type associations []*svcapitypes.NetworkACLAssociation

	bySubnet := func(subnetID string) *svcapitypes.NetworkACLAssociation {
		return &svcapitypes.NetworkACLAssociation{SubnetID: aws.String(subnetID)}
	}
	byRef := func(subnetID, name string) *svcapitypes.NetworkACLAssociation {
		return &svcapitypes.NetworkACLAssociation{
			SubnetID: aws.String(subnetID),
			SubnetRef: &ackv1alpha1.AWSResourceReferenceWrapper{
				From: &ackv1alpha1.AWSResourceReference{Name: aws.String(name)},
			},
		}
	}
	byAssociation := func(id string) *svcapitypes.NetworkACLAssociation {
		return &svcapitypes.NetworkACLAssociation{NetworkACLAssociationID: aws.String(id)}
	}
	// What the read returns: every ID filled in.
	observed := func(id, subnetID string) *svcapitypes.NetworkACLAssociation {
		return &svcapitypes.NetworkACLAssociation{
			NetworkACLAssociationID: aws.String(id),
			NetworkACLID:            aws.String("acl-1"),
			SubnetID:                aws.String(subnetID),
		}
	}

	tests := []struct {
		name      string
		desired   associations
		latest    associations
		different bool
	}{
		{"none", nil, nil, false},
		{"nil and empty", nil, associations{}, false},
		{"same subnet by ID", associations{bySubnet("subnet-a")}, associations{observed("aclassoc-1", "subnet-a")}, false},
		{"same subnet by reference", associations{byRef("subnet-a", "a")}, associations{observed("aclassoc-1", "subnet-a")}, false},
		{
			"same subnets in another order",
			associations{bySubnet("subnet-a"), bySubnet("subnet-b")},
			associations{observed("aclassoc-2", "subnet-b"), observed("aclassoc-1", "subnet-a")},
			false,
		},
		{
			"same subnet, association replaced since the spec was written",
			associations{observed("aclassoc-old", "subnet-a")},
			associations{observed("aclassoc-new", "subnet-a")},
			false,
		},
		{
			"subnet listed twice",
			associations{bySubnet("subnet-a"), bySubnet("subnet-a")},
			associations{observed("aclassoc-1", "subnet-a")},
			false,
		},
		{"same association ID, no subnet", associations{byAssociation("aclassoc-1")}, associations{observed("aclassoc-1", "subnet-a")}, false},
		{"other association ID, no subnet", associations{byAssociation("aclassoc-2")}, associations{observed("aclassoc-1", "subnet-a")}, true},
		{"subnet added", associations{bySubnet("subnet-a"), bySubnet("subnet-b")}, associations{observed("aclassoc-1", "subnet-a")}, true},
		{"subnet removed", associations{bySubnet("subnet-a")}, associations{observed("aclassoc-1", "subnet-a"), observed("aclassoc-2", "subnet-b")}, true},
		{"subnet changed", associations{bySubnet("subnet-b")}, associations{observed("aclassoc-1", "subnet-a")}, true},
		{"all subnets removed", nil, associations{observed("aclassoc-1", "subnet-a")}, true},
		{"first subnet added", associations{bySubnet("subnet-a")}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &resource{ko: &svcapitypes.NetworkACL{Spec: svcapitypes.NetworkACLSpec{Associations: tt.desired}}}
			b := &resource{ko: &svcapitypes.NetworkACL{Spec: svcapitypes.NetworkACLSpec{Associations: tt.latest}}}

			delta := newResourceDelta(a, b)

			assert.Equal(t, tt.different, delta.DifferentAt("Spec.Associations"))
			// The comparison must not change what gets synced or patched.
			assert.Equal(t, []*svcapitypes.NetworkACLAssociation(tt.desired), a.ko.Spec.Associations)
			assert.Equal(t, []*svcapitypes.NetworkACLAssociation(tt.latest), b.ko.Spec.Associations)
		})
	}
}
