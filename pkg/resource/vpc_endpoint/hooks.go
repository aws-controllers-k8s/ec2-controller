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

package vpc_endpoint

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerrors "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"

	"github.com/aws-controllers-k8s/ec2-controller/pkg/tags"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

// https://boto3.amazonaws.com/v1/documentation/api/latest/reference/services/ec2/client/describe_vpc_endpoints.html
const (
	StatusPendingAcceptance = "pendingAcceptance"
	StatusPending           = "pending"
	StatusAvailable         = "available"
	StatusDeleting          = "deleting"
	StatusDeleted           = "deleted"
	StatusRejected          = "rejected"
	StatusFailed            = "failed"
)

// mirrorSecurityGroupIDs sets Spec.SecurityGroupIDs to the IDs of the
// security groups AWS reports on the endpoint, so a group added to or removed
// from the spec shows up in the delta and customUpdateVPCEndpoint calls
// ModifyVpcEndpoint for it. A resource whose spec lists no security groups
// is left as it is: AWS gives such an endpoint the VPC's default security
// group, and a mirrored list would make the update remove every group.
// So removing the list, or setting it to [], on an existing endpoint changes
// nothing in AWS, and the resource still reads synced. AWS would refuse that
// change anyway: ModifyVpcEndpoint rejects removing the last security group
// of an Interface endpoint with "InvalidParameter: An Interface type Vpc
// Endpoint must always have at least one Security Group."
//
// A Gateway endpoint has no security groups. A Gateway spec that lists one
// always differs from the empty list AWS reports, so every reconcile calls
// ModifyVpcEndpoint again and the resource never reads synced.
func mirrorSecurityGroupIDs(ko *svcapitypes.VPCEndpoint) {
	if len(ko.Spec.SecurityGroupIDs) == 0 {
		return
	}
	ids := make([]*string, 0, len(ko.Status.Groups))
	for _, group := range ko.Status.Groups {
		if group != nil && group.GroupID != nil {
			ids = append(ids, group.GroupID)
		}
	}
	ko.Spec.SecurityGroupIDs = ids
}

const (
	privateDNSConflictMinRequeue = 30 * time.Second
	privateDNSConflictMaxRequeue = 15 * time.Minute
	// From AWS: "private-dns-enabled cannot be set because there is already a conflicting DNS domain for <domain> in the VPC <vpc>".
	privateDNSConflictMessage = "conflicting DNS domain"
)

// privateDNSConflictError requeues a private DNS conflict, backing off by CR age, which can exceed how long the conflict has lasted.
func privateDNSConflictError(ctx context.Context, err error, desired *resource) error {
	apiErr, ok := ackerrors.AWSError(err)
	if !ok || apiErr.ErrorCode() != "InvalidParameter" ||
		!strings.Contains(apiErr.ErrorMessage(), privateDNSConflictMessage) {
		return err
	}
	delay := privateDNSConflictRequeueDelay(time.Since(desired.ko.CreationTimestamp.Time)).Round(time.Second)
	ackrtlog.FromContext(ctx).Info("private DNS conflict on CreateVpcEndpoint", "error", err, "requeueAfter", delay)
	msg := fmt.Sprintf("%s; retrying in %s, or set privateDNSEnabled: false to retry now", apiErr.ErrorMessage(), delay)
	return ackrequeue.NeededAfter(
		&smithy.GenericAPIError{Code: apiErr.ErrorCode(), Message: msg, Fault: apiErr.ErrorFault()},
		delay,
	)
}

func privateDNSConflictRequeueDelay(age time.Duration) time.Duration {
	return min(max(age, privateDNSConflictMinRequeue), privateDNSConflictMaxRequeue)
}

func vpcEndpointPending(r *resource) bool {
	if r.ko.Status.State == nil {
		return false
	}
	cs := *r.ko.Status.State
	return cs == StatusPending || cs == StatusPendingAcceptance
}

// addIDToDeleteRequest adds resource's Vpc Endpoint ID to DeleteRequest.
// Return error to indicate to callers that the resource is not yet created.
func addIDToDeleteRequest(r *resource,
	input *svcsdk.DeleteVpcEndpointsInput) error {
	if r.ko.Status.VPCEndpointID == nil {
		return errors.New("unable to extract VPCEndpointID from resource")
	}
	input.VpcEndpointIds = []string{*r.ko.Status.VPCEndpointID}
	return nil
}

func (rm *resourceManager) customUpdateVPCEndpoint(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdateVPCEndpoint")
	defer exit(err)

	// Default `updated` to `desired` because it is likely
	// EC2 `modify` APIs do NOT return output, only errors.
	// If the `modify` calls (i.e. `sync`) do NOT return
	// an error, then the update was successful and desired.Spec
	// (now updated.Spec) reflects the latest resource state.
	updated = rm.concreteResource(desired.DeepCopy())

	// ServiceNetwork DnsOptions are immutable in AWS (silently no-op).
	// Guard before tags.Sync to avoid partial-apply.
	if delta.DifferentAt("Spec.DNSOptions") {
		if latest.ko.Spec.VPCEndpointType != nil && *latest.ko.Spec.VPCEndpointType == "ServiceNetwork" {
			if delta.DifferentAt("Spec.DNSOptions.PrivateDNSPreference") {
				return latest, ackerrors.NewTerminalError(fmt.Errorf("DnsOptions.PrivateDNSPreference cannot be modified for ServiceNetwork endpoints"))
			}
			if delta.DifferentAt("Spec.DNSOptions.DNSRecordIPType") {
				return latest, ackerrors.NewTerminalError(fmt.Errorf("DnsOptions.DNSRecordIPType cannot be modified for ServiceNetwork endpoints"))
			}
			if delta.DifferentAt("Spec.DNSOptions.PrivateDNSSpecifiedDomains") {
				return latest, ackerrors.NewTerminalError(fmt.Errorf("DnsOptions.PrivateDNSSpecifiedDomains cannot be modified for ServiceNetwork endpoints"))
			}
			return latest, ackerrors.NewTerminalError(fmt.Errorf("DnsOptions cannot be modified for ServiceNetwork endpoints"))
		}
	}

	if delta.DifferentAt("Spec.Tags") {
		if err := tags.Sync(
			ctx, rm.sdkapi, rm.metrics, *latest.ko.Status.VPCEndpointID,
			desired.ko.Spec.Tags, latest.ko.Spec.Tags,
		); err != nil {
			return nil, err
		}
	}

	if !delta.DifferentExcept("Spec.Tags") {
		return desired, nil
	}

	// Handle modifications that require ModifyVpcEndpoint API call
	// avoid making the ModifyVpcEndpoint API call if only tags are modified
	input := &svcsdk.ModifyVpcEndpointInput{
		VpcEndpointId: latest.ko.Status.VPCEndpointID,
	}

	if delta.DifferentAt("Spec.SubnetIDs") {
		toAdd, toRemove := calculateSubnetDifferences(
			aws.ToStringSlice(desired.ko.Spec.SubnetIDs),
			aws.ToStringSlice(latest.ko.Spec.SubnetIDs))
		input.AddSubnetIds = toAdd
		input.RemoveSubnetIds = toRemove
	}

	if delta.DifferentAt("Spec.RouteTableIDs") {
		toAdd, toRemove := calculateSubnetDifferences(
			aws.ToStringSlice(desired.ko.Spec.RouteTableIDs),
			aws.ToStringSlice(latest.ko.Spec.RouteTableIDs))
		input.AddRouteTableIds = toAdd
		input.RemoveRouteTableIds = toRemove
	}

	if delta.DifferentAt("Spec.PolicyDocument") {
		input.PolicyDocument = desired.ko.Spec.PolicyDocument
	}

	if delta.DifferentAt("Spec.PrivateDNSEnabled") {
		input.PrivateDnsEnabled = desired.ko.Spec.PrivateDNSEnabled
	}

	if delta.DifferentAt("Spec.SecurityGroupIDs") {
		toAdd, toRemove := calculateSubnetDifferences(
			aws.ToStringSlice(desired.ko.Spec.SecurityGroupIDs),
			aws.ToStringSlice(latest.ko.Spec.SecurityGroupIDs))
		input.AddSecurityGroupIds = toAdd
		input.RemoveSecurityGroupIds = toRemove
	}

	if delta.DifferentAt("Spec.DNSOptions") && desired.ko.Spec.DNSOptions != nil {
		dnsOptions := &svcsdktypes.DnsOptionsSpecification{}
		if desired.ko.Spec.DNSOptions.DNSRecordIPType != nil {
			dnsOptions.DnsRecordIpType = svcsdktypes.DnsRecordIpType(*desired.ko.Spec.DNSOptions.DNSRecordIPType)
		}
		if delta.DifferentAt("Spec.DNSOptions.PrivateDNSPreference") {
			dnsOptions.PrivateDnsPreference = desired.ko.Spec.DNSOptions.PrivateDNSPreference
		}
		if delta.DifferentAt("Spec.DNSOptions.PrivateDNSSpecifiedDomains") {
			dnsOptions.PrivateDnsSpecifiedDomains = aws.ToStringSlice(desired.ko.Spec.DNSOptions.PrivateDNSSpecifiedDomains)
		}
		input.DnsOptions = dnsOptions
	}

	if delta.DifferentAt("Spec.IPAddressType") {
		if desired.ko.Spec.IPAddressType != nil {
			input.IpAddressType = svcsdktypes.IpAddressType(*desired.ko.Spec.IPAddressType)
		}
	}

	_, err = rm.sdkapi.ModifyVpcEndpoint(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "ModifyVpcEndpoint", err)
	if err != nil {
		return nil, err
	}
	if delta.DifferentAt("Spec.SecurityGroupIDs") {
		// Status.Groups still lists the groups from before the change, and a
		// synced resource is read from AWS again only after the resync period,
		// 10 hours by default. A resource that is not synced is read again
		// after the runtime's requeue.DefaultRequeueAfterDuration, 30 seconds.
		ackcondition.SetSynced(updated, corev1.ConditionFalse,
			aws.String("security groups changed; waiting to read them back from AWS"), nil)
	}
	return updated, nil
}

// updateTagSpecificationsInCreateRequest adds
// Tags defined in the Spec to CreateVpcEndpointInput.TagSpecification
// and ensures the ResourceType is always set to 'vpc-endpoint'
func updateTagSpecificationsInCreateRequest(r *resource,
	input *svcsdk.CreateVpcEndpointInput) {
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
		desiredTagSpecs.ResourceType = "vpc-endpoint"
		desiredTagSpecs.Tags = requestedTags
		input.TagSpecifications = []svcsdktypes.TagSpecification{desiredTagSpecs}
	}
}

// calculateSubnetDifferences returns two slices:
// 1. Elements in desired that are not in latest (to add)
// 2. Elements in latest that are not in desired (to remove)
func calculateSubnetDifferences(desired, latest []string) ([]string, []string) {
	if desired == nil {
		desired = []string{}
	}
	if latest == nil {
		latest = []string{}
	}

	desiredMap := make(map[string]bool)
	latestMap := make(map[string]bool)

	for _, id := range desired {
		desiredMap[id] = true
	}
	for _, id := range latest {
		latestMap[id] = true
	}

	var toAdd []string
	var toRemove []string

	// Find elements to add (in desired but not in latest)
	for id := range desiredMap {
		if !latestMap[id] {
			toAdd = append(toAdd, id)
		}
	}

	// Find elements to remove (in latest but not in desired)
	for id := range latestMap {
		if !desiredMap[id] {
			toRemove = append(toRemove, id)
		}
	}

	return toAdd, toRemove
}
