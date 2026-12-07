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

package elastic_ip_address

import (
	"context"
	"strings"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
	"github.com/aws-controllers-k8s/ec2-controller/pkg/tags"
)

// ipamPoolIDPrefix is the prefix of IPAM pool IDs. EC2 reports the IPAM pool an
// address came from in the PublicIpv4Pool field of AllocateAddress and
// DescribeAddresses; neither response carries an IpamPoolId field.
const ipamPoolIDPrefix = "ipam-pool-"

// moveIPAMPoolIDFromPublicIPv4Pool moves an IPAM pool ID that EC2 reported in
// PublicIpv4Pool into Spec.IPAMPoolID, so the spec stays valid for
// AllocateAddress, which rejects an IPAM pool ID in PublicIpv4Pool.
func moveIPAMPoolIDFromPublicIPv4Pool(ko *svcapitypes.ElasticIPAddress) {
	pool := ko.Spec.PublicIPv4Pool
	if pool == nil || !strings.HasPrefix(*pool, ipamPoolIDPrefix) {
		return
	}
	ko.Spec.IPAMPoolID = pool
	ko.Spec.PublicIPv4Pool = nil
}

func (rm *resourceManager) customUpdateElasticIP(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdateElasticIP")
	defer exit(err)

	// Default `updated` to `desired` because it is likely
	// EC2 `modify` APIs do NOT return output, only errors.
	// If the `modify` calls (i.e. `sync`) do NOT return
	// an error, then the update was successful and desired.Spec
	// (now updated.Spec) reflects the latest resource state.
	updated = rm.concreteResource(desired.DeepCopy())

	if delta.DifferentAt("Spec.Tags") {
		if err := tags.Sync(
			ctx, rm.sdkapi, rm.metrics, *latest.ko.Status.AllocationID,
			desired.ko.Spec.Tags, latest.ko.Spec.Tags,
		); err != nil {
			return nil, err
		}
	}

	return updated, nil
}

// updateTagSpecificationsInCreateRequest adds
// Tags defined in the Spec to AllocateAddressInput.TagSpecification
// and ensures the ResourceType is always set to 'elastic-ip'
func updateTagSpecificationsInCreateRequest(r *resource,
	input *svcsdk.AllocateAddressInput) {
	input.TagSpecifications = nil
	desiredTagSpecs := svcsdktypes.TagSpecification{}
	if r.ko.Spec.Tags != nil {
		requestedTags := []svcsdktypes.Tag{}
		for _, desiredTag := range r.ko.Spec.Tags {
			// Add in tags defined in the Spec
			tag := svcsdktypes.Tag{}
			if desiredTag.Key != nil && desiredTag.Value != nil {
				tag.Key = desiredTag.Key
				tag.Value = desiredTag.Value
			}
			requestedTags = append(requestedTags, tag)
		}
		desiredTagSpecs.ResourceType = "elastic-ip"
		desiredTagSpecs.Tags = requestedTags
		input.TagSpecifications = []svcsdktypes.TagSpecification{desiredTagSpecs}
	}
}
