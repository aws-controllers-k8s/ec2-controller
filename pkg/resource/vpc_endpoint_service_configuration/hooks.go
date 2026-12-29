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

package vpc_endpoint_service_configuration

import (
	"context"
	"errors"
	"fmt"
	"time"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	ackutil "github.com/aws-controllers-k8s/runtime/pkg/util"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
	"github.com/aws-controllers-k8s/ec2-controller/pkg/tags"
)

var (
	requeueWaitNotAvailable = ackrequeue.NeededAfter(
		fmt.Errorf("VPCEndpointService is not in %v state yet, requeuing", "Available"),
		5*time.Second,
	)
)

// updateTagSpecificationsInCreateRequest adds
// Tags defined in the Spec to CreateVpcEndpointServiceConfigurationInput.TagSpecification
// and ensures the ResourceType is always set to 'vpc-endpoint-service'
func updateTagSpecificationsInCreateRequest(r *resource,
	input *svcsdk.CreateVpcEndpointServiceConfigurationInput) {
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
		desiredTagSpecs.ResourceType = "vpc-endpoint-service"
		desiredTagSpecs.Tags = requestedTags
		input.TagSpecifications = []svcsdktypes.TagSpecification{desiredTagSpecs}
	}
}

// addIDToDeleteRequest adds resource's Vpc Endpoint Service Configuration ID to DeleteRequest.
// Return error to indicate to callers that the resource is not yet created.
func addIDToDeleteRequest(r *resource,
	input *svcsdk.DeleteVpcEndpointServiceConfigurationsInput) error {
	if r.ko.Status.ServiceID == nil {
		return errors.New("unable to extract ServiceID from resource")
	}
	input.ServiceIds = []string{*r.ko.Status.ServiceID}
	return nil
}

// syncAllowedPrincipals adds & removes allowed principals with the 'ModifyVpcEndpointServicePermissions' API call
func (rm *resourceManager) syncAllowedPrincipals(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("syncAllowedPrincipals")
	defer func(err error) {
		exit(err)
	}(err)

	toAdd := []string{}
	toDelete := []string{}

	currentlyAllowedPrincipals := latest.ko.Spec.AllowedPrincipals
	desiredAllowedPrincipals := desired.ko.Spec.AllowedPrincipals

	// Check if any desired allowed principals need to be added
	for _, p := range desiredAllowedPrincipals {
		if !ackutil.InStringPs(*p, currentlyAllowedPrincipals) {
			toAdd = append(toAdd, *p)
		}
	}

	// Check if any currently allowed principals need to be deleted
	for _, p := range currentlyAllowedPrincipals {
		if !ackutil.InStringPs(*p, desiredAllowedPrincipals) {
			toDelete = append(toDelete, *p)
		}
	}

	// Modify the allowed principals
	rlog.Debug("Syncing Allowed Principals", "toAdd", toAdd, "toDelete", toDelete)
	if err = rm.modifyAllowedPrincipals(ctx, latest, toAdd, toDelete); err != nil {
		return desired, err
	}

	return desired, nil
}

// Makes the AWS API call 'ModifyVpcEndpointServicePermissions' to add and/or remove the allowed principals
func (rm *resourceManager) modifyAllowedPrincipals(
	ctx context.Context,
	latest *resource,
	toAdd []string,
	toDelete []string,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("modifyAllowedPrincipals")
	defer func(err error) {
		exit(err)
	}(err)
	modifyPermissionsInput := &svcsdk.ModifyVpcEndpointServicePermissionsInput{
		ServiceId: latest.ko.Status.ServiceID,
	}

	if len(toAdd) > 0 {
		modifyPermissionsInput.AddAllowedPrincipals = toAdd
	}

	if len(toDelete) > 0 {
		modifyPermissionsInput.RemoveAllowedPrincipals = toDelete
	}

	_, err = rm.sdkapi.ModifyVpcEndpointServicePermissions(ctx, modifyPermissionsInput)
	rm.metrics.RecordAPICall("UPDATE", "ModifyVpcEndpointServicePermissions", err)
	if err != nil {
		return err
	}

	return nil
}

func customPreCompare(
	delta *ackcompare.Delta,
	a *resource,
	b *resource,
) {
	// AWS reports no private DNS name as nil, so an empty one in the spec is no difference.
	if aws.ToString(a.ko.Spec.PrivateDNSName) == "" && b.ko.Spec.PrivateDNSName == nil {
		b.ko.Spec.PrivateDNSName = a.ko.Spec.PrivateDNSName
	}

	desiredRegions := a.ko.Spec.SupportedRegions
	latestRegions := b.ko.Spec.SupportedRegions

	if ackcompare.HasNilDifference(desiredRegions, latestRegions) {
		delta.Add("Spec.SupportedRegions", desiredRegions, latestRegions)
		return
	}

	if len(desiredRegions) != len(latestRegions) {
		delta.Add("Spec.SupportedRegions", desiredRegions, latestRegions)
		return
	}

	for _, r := range desiredRegions {
		if !ackutil.InStringPs(*r, latestRegions) {
			delta.Add("Spec.SupportedRegions", desiredRegions, latestRegions)
			return
		}
	}
}

func (rm *resourceManager) syncSupportedRegions(
	ctx context.Context,
	desired *resource,
	latest *resource,
) error {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("syncSupportedRegions")
	var err error
	defer func() { exit(err) }()

	toAdd := []string{}
	toRemove := []string{}

	for _, r := range desired.ko.Spec.SupportedRegions {
		if !ackutil.InStringPs(*r, latest.ko.Spec.SupportedRegions) {
			toAdd = append(toAdd, *r)
		}
	}

	for _, r := range latest.ko.Spec.SupportedRegions {
		if !ackutil.InStringPs(*r, desired.ko.Spec.SupportedRegions) {
			toRemove = append(toRemove, *r)
		}
	}

	if len(toAdd) == 0 && len(toRemove) == 0 {
		return nil
	}

	input := &svcsdk.ModifyVpcEndpointServiceConfigurationInput{
		ServiceId: latest.ko.Status.ServiceID,
	}
	if len(toAdd) > 0 {
		input.AddSupportedRegions = toAdd
	}
	if len(toRemove) > 0 {
		input.RemoveSupportedRegions = toRemove
	}

	_, err = rm.sdkapi.ModifyVpcEndpointServiceConfiguration(ctx, input)
	rm.metrics.RecordAPICall("UPDATE", "ModifyVpcEndpointServiceConfiguration", err)
	return err
}

// setModifiedFields sets the Add* and Remove* fields of the update request, which the generated code does not map.
func setModifiedFields(
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
	input *svcsdk.ModifyVpcEndpointServiceConfigurationInput,
) {
	if delta.DifferentAt("Spec.NetworkLoadBalancerARNs") {
		input.AddNetworkLoadBalancerArns, input.RemoveNetworkLoadBalancerArns = listChanges(
			desired.ko.Spec.NetworkLoadBalancerARNs, latest.ko.Spec.NetworkLoadBalancerARNs)
	}
	if delta.DifferentAt("Spec.GatewayLoadBalancerARNs") {
		input.AddGatewayLoadBalancerArns, input.RemoveGatewayLoadBalancerArns = listChanges(
			desired.ko.Spec.GatewayLoadBalancerARNs, latest.ko.Spec.GatewayLoadBalancerARNs)
	}
	// AWS sets a default when the spec lists no IP address types, so an unset or empty list is not managed.
	if delta.DifferentAt("Spec.SupportedIPAddressTypes") && len(desired.ko.Spec.SupportedIPAddressTypes) > 0 {
		input.AddSupportedIpAddressTypes, input.RemoveSupportedIpAddressTypes = listChanges(
			desired.ko.Spec.SupportedIPAddressTypes, latest.ko.Spec.SupportedIPAddressTypes)
	}
	if delta.DifferentAt("Spec.PrivateDNSName") && aws.ToString(desired.ko.Spec.PrivateDNSName) == "" {
		input.PrivateDnsName = nil
		input.RemovePrivateDnsName = aws.Bool(true)
	}
}

// listChanges returns the values to add to and to remove from latest to get desired.
func listChanges(desired, latest []*string) (toAdd, toRemove []string) {
	for _, v := range desired {
		if !ackutil.InStringPs(*v, latest) {
			toAdd = append(toAdd, *v)
		}
	}
	for _, v := range latest {
		if !ackutil.InStringPs(*v, desired) {
			toRemove = append(toRemove, *v)
		}
	}
	return toAdd, toRemove
}

// Sets additional fields (not covered by CREATE Op) on the resource's object
func (rm *resourceManager) setAdditionalFields(
	ctx context.Context,
	ko *svcapitypes.VPCEndpointServiceConfiguration,
) (latest *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.setAdditionalFields")
	defer func(err error) { exit(err) }(err)
	permInput := &svcsdk.DescribeVpcEndpointServicePermissionsInput{
		ServiceId: ko.Status.ServiceID,
	}
	var permResp *svcsdk.DescribeVpcEndpointServicePermissionsOutput
	permResp, err = rm.sdkapi.DescribeVpcEndpointServicePermissions(ctx, permInput)
	rm.metrics.RecordAPICall("READ_MANY", "DescribeVpcEndpointServicePermissions", err)
	if err != nil {
		if awsErr, ok := ackerr.AWSError(err); ok && awsErr.ErrorCode() == "UNKNOWN" {
			return nil, ackerr.NotFound
		}
		return nil, err
	}

	if permResp.AllowedPrincipals != nil {
		f0 := []*string{}
		for _, elem := range permResp.AllowedPrincipals {
			if elem.Principal != nil {
				f0 = append(f0, elem.Principal)
			}
		}
		ko.Spec.AllowedPrincipals = f0
	} else {
		ko.Spec.AllowedPrincipals = nil
	}

	return &resource{ko}, nil
}

// checkForMissingRequiredFields validates that all fields required for making a ReadMany
// API call are present in the resource's object. Need to use a custom method a current code-gen
// implementation does not include fields marked with is_primary_key.
func (rm *resourceManager) checkForMissingRequiredFields(r *resource) bool {
	return r.ko.Status.ServiceID == nil
}

var syncTags = tags.Sync
