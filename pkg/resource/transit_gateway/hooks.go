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

package transit_gateway

import (
	"context"
	"fmt"
	"net/netip"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerrors "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/aws-controllers-k8s/ec2-controller/pkg/tags"
)

func isResourceDeleted(r *resource) bool {
	if r.ko.Status.State == nil {
		return true
	}
	status := *r.ko.Status.State
	return status == string(svcsdktypes.TransitGatewayStateDeleted)
}

func isResourcePending(r *resource) bool {
	if r.ko.Status.State == nil {
		return false
	}
	status := *r.ko.Status.State
	return status == string(svcsdktypes.TransitGatewayStatePending)
}

func (rm *resourceManager) customUpdateTransitGateway(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdateTransitGateway")
	defer exit(err)

	// Default `updated` to `desired` because it is likely
	// EC2 `modify` APIs do NOT return output, only errors.
	// If the `modify` calls (i.e. `sync`) do NOT return
	// an error, then the update was successful and desired.Spec
	// (now updated.Spec) reflects the latest resource state.
	updated = rm.concreteResource(desired.DeepCopy())

	// The CRD rejects editing multicastSupport, but not removing it and adding
	// it back with another value. Stop before changing anything else.
	if desired.ko.Spec.Options != nil && desired.ko.Spec.Options.MulticastSupport != nil &&
		latest.ko.Spec.Options != nil && latest.ko.Spec.Options.MulticastSupport != nil &&
		delta.DifferentAt("Spec.Options.MulticastSupport") {
		return latest, ackerrors.NewTerminalError(fmt.Errorf(
			"options.multicastSupport cannot be modified after the transit gateway is created, it is %q; remove the field to clear this error",
			*latest.ko.Spec.Options.MulticastSupport,
		))
	}

	if delta.DifferentAt("Spec.Tags") {
		if err := tags.Sync(
			ctx, rm.sdkapi, rm.metrics, *latest.ko.Status.TransitGatewayID,
			desired.ko.Spec.Tags, latest.ko.Spec.Tags,
		); err != nil {
			return nil, err
		}
	}

	if input := newModifyTransitGatewayInput(desired, latest, delta); input != nil {
		// AWS rejects a change while the last one is still being applied.
		if latest.ko.Status.State == nil ||
			*latest.ko.Status.State != string(svcsdktypes.TransitGatewayStateAvailable) {
			return latest, requeueWaitUntilCanModify(latest)
		}
		var resp *svcsdk.ModifyTransitGatewayOutput
		resp, err = rm.sdkapi.ModifyTransitGateway(ctx, input)
		rm.metrics.RecordAPICall("UPDATE", "ModifyTransitGateway", err)
		if err != nil {
			return nil, err
		}
		// The gateway can be modifying while AWS applies the change. If so,
		// requeue to read back the result once it's available.
		if resp.TransitGateway != nil {
			updated.ko.Status.State = aws.String(string(resp.TransitGateway.State))
		}
		if resp.TransitGateway == nil ||
			resp.TransitGateway.State != svcsdktypes.TransitGatewayStateAvailable {
			return updated, ackrequeue.NeededAfter(
				fmt.Errorf("transit gateway is being modified"),
				ackrequeue.DefaultRequeueAfterDuration,
			)
		}
	}

	return updated, nil
}

// newModifyTransitGatewayInput returns the ModifyTransitGateway request for
// the description and options that differ, or nil if there are none. A field
// the spec doesn't set is left as it is in AWS. ModifyTransitGateway can't
// change multicastSupport, see customUpdateTransitGateway.
func newModifyTransitGatewayInput(
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) *svcsdk.ModifyTransitGatewayInput {
	input := &svcsdk.ModifyTransitGatewayInput{
		TransitGatewayId: latest.ko.Status.TransitGatewayID,
	}
	changed := false
	if delta.DifferentAt("Spec.Description") && desired.ko.Spec.Description != nil {
		input.Description = desired.ko.Spec.Description
		changed = true
	}

	d := desired.ko.Spec.Options
	if d != nil && delta.DifferentAt("Spec.Options") {
		opts := &svcsdktypes.ModifyTransitGatewayOptions{}
		if d.AmazonSideASN != nil && delta.DifferentAt("Spec.Options.AmazonSideASN") {
			opts.AmazonSideAsn = d.AmazonSideASN
			changed = true
		}
		if d.AutoAcceptSharedAttachments != nil && delta.DifferentAt("Spec.Options.AutoAcceptSharedAttachments") {
			opts.AutoAcceptSharedAttachments = svcsdktypes.AutoAcceptSharedAttachmentsValue(*d.AutoAcceptSharedAttachments)
			changed = true
		}
		if d.DefaultRouteTableAssociation != nil && delta.DifferentAt("Spec.Options.DefaultRouteTableAssociation") {
			opts.DefaultRouteTableAssociation = svcsdktypes.DefaultRouteTableAssociationValue(*d.DefaultRouteTableAssociation)
			changed = true
		}
		if d.DefaultRouteTablePropagation != nil && delta.DifferentAt("Spec.Options.DefaultRouteTablePropagation") {
			opts.DefaultRouteTablePropagation = svcsdktypes.DefaultRouteTablePropagationValue(*d.DefaultRouteTablePropagation)
			changed = true
		}
		if d.DNSSupport != nil && delta.DifferentAt("Spec.Options.DNSSupport") {
			opts.DnsSupport = svcsdktypes.DnsSupportValue(*d.DNSSupport)
			changed = true
		}
		if d.VPNECMPSupport != nil && delta.DifferentAt("Spec.Options.VPNECMPSupport") {
			opts.VpnEcmpSupport = svcsdktypes.VpnEcmpSupportValue(*d.VPNECMPSupport)
			changed = true
		}
		// latest has options here, as the delta has no path below
		// Spec.Options when one side has none.
		if d.TransitGatewayCIDRBlocks != nil && delta.DifferentAt("Spec.Options.TransitGatewayCIDRBlocks") {
			toAdd, toRemove := cidrBlocksDifference(d.TransitGatewayCIDRBlocks, latest.ko.Spec.Options.TransitGatewayCIDRBlocks)
			if len(toAdd) > 0 || len(toRemove) > 0 {
				opts.AddTransitGatewayCidrBlocks = toAdd
				opts.RemoveTransitGatewayCidrBlocks = toRemove
				changed = true
			}
		}
		input.Options = opts
	}

	if !changed {
		return nil
	}
	return input
}

// customPreCompare compares the CIDR blocks as prefixes, which the generated
// compare skips. AWS stores an IPv6 block in its canonical form, so it reads
// FD00:00AB::/64 back as fd00:ab::/64. A spec that doesn't set the blocks
// leaves them as they are in AWS.
func customPreCompare(delta *ackcompare.Delta, a *resource, b *resource) {
	if a.ko.Spec.Options == nil || b.ko.Spec.Options == nil || a.ko.Spec.Options.TransitGatewayCIDRBlocks == nil {
		return
	}
	toAdd, toRemove := cidrBlocksDifference(a.ko.Spec.Options.TransitGatewayCIDRBlocks, b.ko.Spec.Options.TransitGatewayCIDRBlocks)
	if len(toAdd) > 0 || len(toRemove) > 0 {
		delta.Add("Spec.Options.TransitGatewayCIDRBlocks", a.ko.Spec.Options.TransitGatewayCIDRBlocks, b.ko.Spec.Options.TransitGatewayCIDRBlocks)
	}
}

// cidrBlocksDifference returns the desired blocks that latest doesn't have, as
// desired writes them, and the latest blocks that desired doesn't have, as
// latest writes them. Blocks are compared as prefixes, or as strings if they
// don't parse.
func cidrBlocksDifference(desired, latest []*string) (toAdd, toRemove []string) {
	key := func(block string) string {
		if prefix, err := netip.ParsePrefix(block); err == nil {
			return prefix.String()
		}
		return block
	}
	missing := func(from, in []*string) []string {
		have := map[string]bool{}
		for _, block := range in {
			have[key(aws.ToString(block))] = true
		}
		var blocks []string
		for _, block := range from {
			k := key(aws.ToString(block))
			if !have[k] {
				blocks = append(blocks, aws.ToString(block))
				have[k] = true
			}
		}
		return blocks
	}
	return missing(desired, latest), missing(latest, desired)
}

// requeueWaitUntilCanModify returns a requeue that waits for the transit
// gateway to be available before it is modified.
func requeueWaitUntilCanModify(r *resource) *ackrequeue.RequeueNeededAfter {
	return ackrequeue.NeededAfter(
		fmt.Errorf(
			"transit gateway is in state %q, it can't be modified until it is %q",
			aws.ToString(r.ko.Status.State), svcsdktypes.TransitGatewayStateAvailable,
		),
		ackrequeue.DefaultRequeueAfterDuration,
	)
}

// updateTagSpecificationsInCreateRequest adds
// Tags defined in the Spec to CreateTransitGatewayInput.TagSpecification
// and ensures the ResourceType is always set to 'transit-gateway'
func updateTagSpecificationsInCreateRequest(r *resource,
	input *svcsdk.CreateTransitGatewayInput) {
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
		desiredTagSpecs.ResourceType = "transit-gateway"
		desiredTagSpecs.Tags = requestedTags
		input.TagSpecifications = []svcsdktypes.TagSpecification{desiredTagSpecs}
	}
}
