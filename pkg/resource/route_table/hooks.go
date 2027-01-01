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

package route_table

import (
	"context"
	"net/netip"
	"strings"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
	"github.com/aws-controllers-k8s/ec2-controller/pkg/tags"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
)

const LocalRouteGateway = "local"

// routesChangedReason and routesChangedMessage are the reason and the message of
// the ACK.ResourceSynced condition that setRoutesChanged sets.
var (
	routesChangedReason  = "RoutesChanged"
	routesChangedMessage = "routes changed; waiting to read them back from AWS"
)

// createRoutes creates the routes of r. It returns true if there were any to
// create.
func (rm *resourceManager) createRoutes(
	ctx context.Context,
	r *resource,
) (changed bool, err error) {
	return rm.syncRoutes(ctx, r, nil)
}

// syncRoutes creates and deletes routes so that the route table has those of
// desired. It returns true if it created or deleted any: the delta can have only
// routes that the controller does not manage, see excludeAWSRoute.
func (rm *resourceManager) syncRoutes(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (changed bool, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.syncRoutes")
	defer func(err error) { exit(err) }(err)

	if latest != nil {
		latest.ko.Spec.Routes = removeLocalRoute(latest.ko.Spec.Routes)
		latest.ko.Spec.Routes, err = rm.excludeAWSRoute(ctx, latest.ko.Spec.Routes)
		if err != nil {
			return false, err
		}
	}
	if desired != nil {
		desired.ko.Spec.Routes = removeLocalRoute(desired.ko.Spec.Routes)
		desired.ko.Spec.Routes, err = rm.excludeAWSRoute(ctx, desired.ko.Spec.Routes)
		if err != nil {
			return false, err
		}
	}

	// Get the routes that need to be added and deleted, by checking for
	// differences between desired and latest.
	var toAdd, toDelete []*svcapitypes.CreateRouteInput
	if latest != nil {
		toAdd, toDelete = getRoutesDifference(desired.ko.Spec.Routes, latest.ko.Spec.Routes)
	} else {
		// If method is called from the createRoutes method, then latest is nil
		// and all routes must be added, as non exist yet.
		toAdd = desired.ko.Spec.Routes
	}

	// Delete and add the routes that were found to be different between desired
	// and latest.
	for _, route := range toDelete {
		rlog.Debug("deleting route from route table")
		if err = rm.deleteRoute(ctx, latest, *route); err != nil {
			return false, err
		}
	}
	for _, route := range toAdd {
		rlog.Debug("adding route to route table")
		if err = rm.createRoute(ctx, desired, *route); err != nil {
			return false, err
		}
	}

	return len(toAdd) > 0 || len(toDelete) > 0, nil
}

func (rm *resourceManager) createRoute(
	ctx context.Context,
	r *resource,
	c svcapitypes.CreateRouteInput,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.createRoute")
	defer func(err error) { exit(err) }(err)

	input := rm.newCreateRouteInput(c)
	// Routes should only be configurable for the
	// RouteTable in which they are defined
	input.RouteTableId = r.ko.Status.RouteTableID
	_, err = rm.sdkapi.CreateRoute(ctx, input)
	rm.metrics.RecordAPICall("CREATE", "CreateRoute", err)
	return err
}

func (rm *resourceManager) deleteRoute(
	ctx context.Context,
	r *resource,
	c svcapitypes.CreateRouteInput,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.deleteRoute")
	defer func(err error) { exit(err) }(err)

	input := rm.newDeleteRouteInput(c)
	// Routes should only be configurable for the
	// RouteTable in which they are defined
	input.RouteTableId = r.ko.Status.RouteTableID
	_, err = rm.sdkapi.DeleteRoute(ctx, input)
	rm.metrics.RecordAPICall("DELETE", "DeleteRoute", err)
	return err
}

func (rm *resourceManager) customUpdateRouteTable(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdateRouteTable")
	defer func(err error) { exit(err) }(err)

	// Default `updated` to `desired` because it is likely
	// EC2 `modify` APIs do NOT return output, only errors.
	// If the `modify` calls (i.e. `sync`) do NOT return
	// an error, then the update was successful and desired.Spec
	// (now updated.Spec) reflects the latest resource state.
	updated = rm.concreteResource(desired.DeepCopy())

	if delta.DifferentAt("Spec.Tags") {
		if err := tags.Sync(
			ctx, rm.sdkapi, rm.metrics,
			*latest.ko.Status.RouteTableID,
			desired.ko.Spec.Tags, latest.ko.Spec.Tags,
		); err != nil {
			return nil, err
		}
	}

	if delta.DifferentAt("Spec.Routes") {
		changed, err := rm.syncRoutes(ctx, desired, latest)
		if err != nil {
			return nil, err
		}
		if changed {
			setRoutesChanged(updated)
		}
	}

	newDesired := rm.concreteResource(desired.DeepCopy())
	newDesired.ko.Status = updated.ko.Status
	return newDesired, nil
}

func (rm *resourceManager) requiredFieldsMissingForCreateRoute(
	r *resource,
) bool {
	return r.ko.Status.RouteTableID == nil
}

// addRoutesToStatus takes a RouteTable from an aws-sdk output
// and adds its Routes to RouteTable.Status.RouteStatuses.
// This cannot be auto-generated because the code-generator already associates
// RouteTable's Routes from aws-sdk output with RouteTable.Spec.Routes.
func (rm *resourceManager) addRoutesToStatus(
	ko *svcapitypes.RouteTable,
	routeTable svcsdktypes.RouteTable,
) {
	ko.Status.RouteStatuses = nil
	if routeTable.Routes != nil {
		routesInStatus := []*svcapitypes.Route{}
		for _, r := range routeTable.Routes {
			routesInStatus = append(routesInStatus, rm.setResourceRoute(r))
		}
		ko.Status.RouteStatuses = routesInStatus
	}
}

// setRoutesChanged marks r, whose routes the controller has just changed, as not
// synced, so that the runtime reads it from AWS again after
// requeue.DefaultRequeueAfterDuration, 30 seconds.
//
// EC2 is eventually consistent: DescribeRouteTables may still return the old
// routes right after CreateRoute or DeleteRoute. A synced resource is read again
// only after the resync period, 10 hours by default.
func setRoutesChanged(r *resource) {
	ackcondition.SetSynced(r, corev1.ConditionFalse, &routesChangedMessage, &routesChangedReason)
}

// tagsEqual aliases tags.Equal so the generated sdk.go hooks can call it
// without importing pkg/tags directly.
var tagsEqual = tags.Equal

// customPreCompare ensures that default values of types are initialised and
// server side defaults are excluded from the delta.
// The left side (`A`) of any `Spec.Routes` diff contains the routes that are
// desired, but do not exist. Analogously, the right side (`B`) contains the
// routes that exist, but are not desired.
func customPreCompare(
	delta *ackcompare.Delta,
	a *resource,
	b *resource,
) {
	a.ko.Spec.Routes = removeLocalRoute(a.ko.Spec.Routes)
	b.ko.Spec.Routes = removeLocalRoute(b.ko.Spec.Routes)

	desired, latest := getRoutesDifference(a.ko.Spec.Routes, b.ko.Spec.Routes)

	if len(desired) > 0 || len(latest) > 0 {
		delta.Add("Spec.Routes", a.ko.Spec.Routes, b.ko.Spec.Routes)
	}
}

// getRoutesDifference compares the desired and latest routes. It returns the
// routes that are different and must be added or deleted.
func getRoutesDifference(desired, latest []*svcapitypes.CreateRouteInput) (toAdd, toDelete []*svcapitypes.CreateRouteInput) {
	toDelete = make([]*svcapitypes.CreateRouteInput, len(latest))
	copy(toDelete, latest)

	remove := func(s []*svcapitypes.CreateRouteInput, i int) []*svcapitypes.CreateRouteInput {
		if i < len(s)-1 { // if not last element just copy the last element to where the removed element was
			s[i] = s[len(s)-1]
		}
		return s[:len(s)-1]
	}

	// Routes that are desired, but already exist in latest, can be ignored. The
	// toDelete slice is a copy of latest and will be slowly modified so that at
	// the end it only contains routes that exist in latest, but are not
	// desired.
	for _, routeA := range desired {
		found := false
		for idx, routeB := range toDelete {
			if sameRoute(routeA, routeB) {
				toDelete = remove(toDelete, idx)
				found = true
				break
			}
		}
		if !found {
			toAdd = append(toAdd, routeA.DeepCopy())
		}
	}

	return toAdd, toDelete
}

// sameRoute returns true if latest, a route read from EC2, is the desired route.
// A difference that EC2 makes itself does not count: it would never go away, and
// the controller would delete and create the route in every reconciliation.
func sameRoute(desired, latest *svcapitypes.CreateRouteInput) bool {
	desired, latest = desired.DeepCopy(), latest.DeepCopy()
	// EC2 returns the canonical form of a CIDR block: 10.0.0.0/24 for
	// 10.0.0.1/24.
	for _, route := range []*svcapitypes.CreateRouteInput{desired, latest} {
		route.DestinationCIDRBlock = canonicalCIDR(route.DestinationCIDRBlock)
		route.DestinationIPv6CIDRBlock = canonicalCIDR(route.DestinationIPv6CIDRBlock)
	}
	// EC2 returns both the instance and its network interface, whichever of
	// them the route was created with.
	if desired.InstanceID != nil && desired.NetworkInterfaceID == nil {
		latest.NetworkInterfaceID = nil
	}
	if desired.NetworkInterfaceID != nil && desired.InstanceID == nil {
		latest.InstanceID = nil
	}
	return len(compareCreateRouteInput(desired, latest).Differences) == 0
}

// canonicalCIDR returns the canonical form of cidr, or cidr itself if it is nil
// or not a CIDR block.
func canonicalCIDR(cidr *string) *string {
	if cidr == nil {
		return nil
	}
	prefix, err := netip.ParsePrefix(*cidr)
	if err != nil {
		return cidr
	}
	canonical := prefix.Masked().String()
	return &canonical
}

// removeLocalRoute will filter out any routes that have a gateway ID that
// matches the local gateway. Every route table contains a local route for
// communication within the VPC, which cannot be deleted or modified, and should
// not be included as part of the spec.
func removeLocalRoute(
	routes []*svcapitypes.CreateRouteInput,
) (ret []*svcapitypes.CreateRouteInput) {
	ret = make([]*svcapitypes.CreateRouteInput, 0)

	for _, route := range routes {
		if route.GatewayID == nil || *route.GatewayID != LocalRouteGateway {
			ret = append(ret, route)
		}
	}

	return ret
}

func (rm *resourceManager) excludeAWSRoute(
	ctx context.Context,
	routes []*svcapitypes.CreateRouteInput,
) (ret []*svcapitypes.CreateRouteInput, err error) {
	ret = make([]*svcapitypes.CreateRouteInput, 0)
	var prefixListIds []string

	// Preparing a list of prefixIds from all the DestinationPrefixListIDs in Routes
	// This is to prevent multiple AWS API calls of DescribeManagedPrefixLists

	ret = lo.Reject(routes, func(route *svcapitypes.CreateRouteInput, index int) bool {
		return route.DestinationPrefixListID != nil
	})

	prefixListRoutes := lo.Filter(routes, func(route *svcapitypes.CreateRouteInput, index int) bool {
		return route.DestinationPrefixListID != nil
	})

	prefixListIds = lo.Map(prefixListRoutes, func(route *svcapitypes.CreateRouteInput, _ int) string {
		return *route.DestinationPrefixListID
	})

	input := &svcsdk.DescribeManagedPrefixListsInput{}
	input.PrefixListIds = prefixListIds
	resp, err := rm.sdkapi.DescribeManagedPrefixLists(ctx, input)
	rm.metrics.RecordAPICall("READ_MANY", "DescribeManagedPrefixLists", nil)
	if err != nil {
		return ret, nil
	}

	m := lo.FilterMap(resp.PrefixLists, func(mpl svcsdktypes.ManagedPrefixList, _ int) (string, bool) {
		if strings.EqualFold(*mpl.OwnerId, "AWS") {
			return *mpl.PrefixListId, true
		}
		return "", false
	})

	filtered_routes := lo.FilterMap(prefixListRoutes, func(route *svcapitypes.CreateRouteInput, _ int) (*svcapitypes.CreateRouteInput, bool) {
		found := lo.IndexOf(m, *route.DestinationPrefixListID)
		if found == -1 {
			return route, true
		}
		return nil, false
	})
	ret = append(ret, filtered_routes...)

	return ret, nil
}

// updateTagSpecificationsInCreateRequest adds
// Tags defined in the Spec to CreateRouteTableInput.TagSpecification
// and ensures the ResourceType is always set to 'route-table'
func updateTagSpecificationsInCreateRequest(r *resource,
	input *svcsdk.CreateRouteTableInput) {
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
		desiredTagSpecs.ResourceType = "route-table"
		desiredTagSpecs.Tags = requestedTags
		input.TagSpecifications = []svcsdktypes.TagSpecification{desiredTagSpecs}
	}
}
