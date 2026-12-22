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

package security_group

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sort"
	"strconv"
	"strings"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	smithy "github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
	"github.com/aws-controllers-k8s/ec2-controller/pkg/tags"
)

// addRulesToSpec updates a resource's Spec EgressRules and IngressRules
// using data from a DescribeSecurityGroups response
func (rm *resourceManager) addRulesToSpec(
	ko *svcapitypes.SecurityGroup,
	resp svcsdktypes.SecurityGroup,
) {
	// if there are no rules to add to Spec, then
	// set Spec rules to nil to align with latest state;
	// otherwise, data from an older version of the
	// resource will persist.
	ko.Spec.IngressRules = nil
	ko.Spec.EgressRules = nil

	if resp.IpPermissions != nil {
		specIngress := []*svcapitypes.IPPermission{}
		for _, ip := range resp.IpPermissions {
			specIngress = append(specIngress, rm.setResourceIPPermission(&ip))
		}
		ko.Spec.IngressRules = specIngress
	}
	if resp.IpPermissionsEgress != nil {
		specEgress := []*svcapitypes.IPPermission{}
		for _, ep := range resp.IpPermissionsEgress {
			specEgress = append(specEgress, rm.setResourceIPPermission(&ep))
		}
		ko.Spec.EgressRules = specEgress
	}
}

// getRules calls DescribeSecurityGroupRules
// and returns the  response data to populate a Security Group's
// Status.Rules
func (rm *resourceManager) getRules(
	ctx context.Context,
	res *resource,
) (rules []*svcapitypes.SecurityGroupRule, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.getRules")
	defer exit(err)

	groupIDFilter := "group-id"
	input := &svcsdk.DescribeSecurityGroupRulesInput{
		Filters: []svcsdktypes.Filter{
			{
				Name:   &groupIDFilter,
				Values: []string{*res.ko.Status.ID},
			},
		},
	}

	var resp *svcsdk.DescribeSecurityGroupRulesOutput
	for {
		resp, err = rm.sdkapi.DescribeSecurityGroupRules(ctx, input)
		rm.metrics.RecordAPICall("READ_MANY", "DescribeSecurityGroupRules", err)
		if err != nil || resp == nil {
			break
		}
		for _, sgRule := range resp.SecurityGroupRules {
			rules = append(rules, rm.setResourceSecurityGroupRule(&sgRule))
		}
		if resp.NextToken == nil || *resp.NextToken == "" {
			break
		}
		input.NextToken = resp.NextToken
	}
	if err != nil {
		return nil, err
	}

	return rules, nil
}

func (rm *resourceManager) requiredFieldsMissingForSGRule(
	r *resource,
) bool {
	return r.ko.Status.ID == nil
}

// referencesResolved checks that any referenced security group actually exists in AWS, before proceeding with syncSGRules.
// This is required because Rules.UserIDGroupPairs.GroupID.skip_resource_state_validations is set to true,
// meaning that any state validations performed at runtime, during ResolveReferences step, are being skipped.
func (rm *resourceManager) referencesResolved(
	r *resource,
) bool {
	for _, rule := range r.ko.Spec.IngressRules {
		for _, groupPair := range rule.UserIDGroupPairs {
			if groupPair.GroupRef != nil && groupPair.GroupID == nil {
				return false
			}
		}
	}
	for _, rule := range r.ko.Spec.EgressRules {
		for _, groupPair := range rule.UserIDGroupPairs {
			if groupPair.GroupRef != nil && groupPair.GroupID == nil {
				return false
			}
		}
	}
	return true
}

// icmpv6Protocol is the canonical protocol name canonicalizeProtocol emits for
// protocol 58. Unlike icmp, icmpv6 does not require an ICMP type/code, so the
// spec may omit fromPort/toPort while AWS returns the "all types and codes"
// wildcard as -1/-1 on read-back.
const icmpv6Protocol = "icmpv6"

// portCarryingProtocols are the protocols EC2 keeps a port range for (or, for
// ICMP, an overloaded type/code) on read-back. For every other protocol -- "-1"
// (all traffic) and any other IP protocol number such as 50 (ESP) or 47 (GRE)
// -- AWS omits fromPort/toPort on read-back. Keyed by the canonical name
// canonicalizeProtocol emits (numeric 6/17/1/58 are mapped to tcp/udp/icmp/icmpv6
// first).
var portCarryingProtocols = map[string]struct{}{
	"tcp":          {},
	"udp":          {},
	"icmp":         {},
	icmpv6Protocol: {},
}

// wellKnownProtocols are the IANA protocol numbers EC2 returns by name on
// read-back, so a numeric spec value ("6") would otherwise differ forever from
// the name ("tcp"). Other protocols (and "-1") are already canonical.
var wellKnownProtocols = map[string]string{
	"1":  "icmp",
	"6":  "tcp",
	"17": "udp",
	"58": "icmpv6",
}

// canonicalizeProtocol maps a numeric IpProtocol to the name EC2 returns;
// unknown protocols and names pass through unchanged.
func canonicalizeProtocol(proto *string) *string {
	if proto == nil {
		return nil
	}
	if name, ok := wellKnownProtocols[*proto]; ok {
		return &name
	}
	return proto
}

// canonicalizeCIDR rewrites a CIDR to the exact network form AWS stores and
// returns on read-back: a network mask is built one byte at a time from the
// prefix length and ANDed with the address, masking off every host bit. The
// masked address is rendered in the same text form AWS returns -- dotted-quad
// for IPv4, RFC 5952 lowercase zero-compressed for IPv6 -- so "100.68.0.18/18"
// -> "100.68.0.0/18" and "2001:DB8:abcd:0012::1/64" -> "2001:db8:abcd:12::/64".
//
// Applying this conversion before the delta comparison is what stops the
// spurious diff: the desired spec form and the AWS read-back form collapse to
// the identical network.
//
// A value that is not a well-formed CIDR -- or whose prefix is longer than the
// address, which AWS rejects -- passes through unchanged.
func canonicalizeCIDR(cidr *string) *string {
	if cidr == nil {
		return nil
	}
	slash := strings.LastIndex(*cidr, "/")
	if slash < 0 {
		return cidr
	}
	ip := net.ParseIP((*cidr)[:slash])
	prefixLength, err := strconv.Atoi((*cidr)[slash+1:])
	if ip == nil || err != nil || prefixLength < 0 {
		return cidr
	}

	// Use the canonical byte layout: 4 bytes for IPv4, 16 for IPv6.
	addr := ip.To4()
	if addr == nil {
		addr = ip.To16()
	}
	if addr == nil {
		return cidr
	}

	// Build the network mask one byte at a time and AND it into the address.
	// Bytes past the prefix stay zero, which is the host-bit masking.
	remaining := prefixLength
	network := make(net.IP, len(addr))
	for i := 0; i < len(addr) && remaining > 0; i++ {
		var maskByte byte
		if remaining > 8 {
			maskByte = 0xff
			remaining -= 8
		} else {
			maskByte = byte(((1 << remaining) - 1) << (8 - remaining))
			remaining = 0
		}
		network[i] = addr[i] & maskByte
	}
	// remaining != 0 means the prefix is longer than the address (e.g. /40 on an
	// IPv4 address); AWS treats this as malformed, so leave it untouched.
	if remaining != 0 {
		return cidr
	}

	canon := network.String() + "/" + strconv.Itoa(prefixLength)
	return &canon
}

// customPostCompare compares Spec.IngressRules/EgressRules, which the generated
// delta skips (they are marked compare.is_ignored). It normalises canonical
// *copies* of both sides -- never a or b, which become the merge-patch base in
// patchResourceMetadataAndSpec -- so the server-side rule normalisation behind
// aws-controllers-k8s/community#2822 never drives a spurious diff, while genuine
// changes still register. See canonicalizeRuleList and canonicalizeGroupPair for
// the specific normalisations.
func customPostCompare(
	delta *ackcompare.Delta,
	a *resource,
	b *resource,
) {
	if a == nil || b == nil || a.ko == nil || b.ko == nil {
		return
	}
	// Rule canonicalisation needs the SG's ID and owner account, which are nil
	// pre-create. Skip rather than emit an unreliable diff; the next reconcile
	// recomputes it once the identity is known.
	if !securityGroupIdentityKnown(a) || !securityGroupIdentityKnown(b) {
		return
	}
	aIngress, aEgress := canonicalizeCopiedRuleLists(a)
	bIngress, bEgress := canonicalizeCopiedRuleLists(b)
	if !equality.Semantic.DeepEqual(aIngress, bIngress) {
		delta.Add("Spec.IngressRules", a.ko.Spec.IngressRules, b.ko.Spec.IngressRules)
	}
	if !equality.Semantic.DeepEqual(aEgress, bEgress) {
		delta.Add("Spec.EgressRules", a.ko.Spec.EgressRules, b.ko.Spec.EgressRules)
	}
}

// securityGroupIdentityKnown reports whether the SG's ID and owner account are
// populated -- both required for a meaningful rule delta, and only set
// post-create.
func securityGroupIdentityKnown(r *resource) bool {
	return r != nil && r.ko != nil &&
		r.ko.Status.ID != nil &&
		r.ko.Status.ACKResourceMetadata != nil &&
		r.ko.Status.ACKResourceMetadata.OwnerAccountID != nil
}

// canonicalizeCopiedRuleLists returns canonical *copies* of r's rule lists; r is
// never mutated. Used only for delta comparison, never the sync path (which
// authorises/revokes the raw spec rules). Precondition (guaranteed by
// customPostCompare's identity guard): Status.ID and OwnerAccountID are non-nil.
func canonicalizeCopiedRuleLists(
	r *resource,
) (ingress []*svcapitypes.IPPermission, egress []*svcapitypes.IPPermission) {
	selfID := *r.ko.Status.ID
	ownerAccountID := string(*r.ko.Status.ACKResourceMetadata.OwnerAccountID)
	ingress = canonicalizeRuleList(deepCopyRuleList(r.ko.Spec.IngressRules), selfID, ownerAccountID)
	egress = canonicalizeRuleList(deepCopyRuleList(r.ko.Spec.EgressRules), selfID, ownerAccountID)
	return ingress, egress
}

// deepCopyRuleList deep-copies a rule list so canonicalisation never touches the
// caller's data. nil in -> nil out (absent and empty stay equal).
func deepCopyRuleList(rules []*svcapitypes.IPPermission) []*svcapitypes.IPPermission {
	if rules == nil {
		return nil
	}
	out := make([]*svcapitypes.IPPermission, len(rules))
	for i, r := range rules {
		out[i] = r.DeepCopy()
	}
	return out
}

// canonicalizeRuleList normalises each rule and its grants, aggregates rules
// sharing the same (protocol, fromPort, toPort) key, and returns them
// deterministically sorted. nil in -> nil out.
func canonicalizeRuleList(
	rules []*svcapitypes.IPPermission,
	selfID string,
	ownerAccountID string,
) []*svcapitypes.IPPermission {
	if rules == nil {
		return nil
	}

	// Per-rule field normalisation to match the AWS read-back form.
	for _, rule := range rules {
		if rule == nil {
			continue
		}
		rule.IPProtocol = canonicalizeProtocol(rule.IPProtocol)
		if rule.IPProtocol != nil {
			proto := *rule.IPProtocol
			if _, carriesPorts := portCarryingProtocols[proto]; !carriesPorts {
				// AWS omits the port range for every protocol outside
				// {tcp, udp, icmp, icmpv6}: "-1" (all traffic) and any other IP
				// protocol number such as 50 (ESP) or 47 (GRE). Drop them so the
				// spec form matches the read-back form.
				rule.FromPort = nil
				rule.ToPort = nil
			} else if proto == icmpv6Protocol {
				// icmpv6 overloads fromPort/toPort as ICMP type/code and, unlike
				// icmp, allows omitting them: the spec may leave them nil while AWS
				// returns the "all types and codes" wildcard as -1/-1 on read-back.
				// Collapse that -1 wildcard to nil so the omitted and explicit
				// spellings compare equal. A real type/code (0-255) is left
				// untouched, and icmp (which requires a type/code) is unaffected.
				if rule.FromPort != nil && *rule.FromPort == -1 {
					rule.FromPort = nil
				}
				if rule.ToPort != nil && *rule.ToPort == -1 {
					rule.ToPort = nil
				}
			}
		}
		for _, r := range rule.IPRanges {
			if r != nil {
				r.CIDRIP = canonicalizeCIDR(r.CIDRIP)
			}
		}
		for _, r := range rule.IPv6Ranges {
			if r != nil {
				r.CIDRIPv6 = canonicalizeCIDR(r.CIDRIPv6)
			}
		}
		for _, pair := range rule.UserIDGroupPairs {
			canonicalizeGroupPair(pair, selfID, ownerAccountID)
		}
	}

	// AWS merges grants sharing a (protocol, fromPort, toPort) key into one
	// IpPermission; aggregate the same way, keeping first-seen order.
	byKey := map[string]*svcapitypes.IPPermission{}
	order := make([]string, 0, len(rules))
	for _, rule := range rules {
		if rule == nil {
			continue
		}
		key := ruleAggregationKey(rule)
		if existing, ok := byKey[key]; ok {
			existing.IPRanges = append(existing.IPRanges, rule.IPRanges...)
			existing.IPv6Ranges = append(existing.IPv6Ranges, rule.IPv6Ranges...)
			existing.PrefixListIDs = append(existing.PrefixListIDs, rule.PrefixListIDs...)
			existing.UserIDGroupPairs = append(existing.UserIDGroupPairs, rule.UserIDGroupPairs...)
			continue
		}
		// Copy so aggregation never aliases the caller's backing arrays.
		merged := &svcapitypes.IPPermission{
			FromPort:         rule.FromPort,
			ToPort:           rule.ToPort,
			IPProtocol:       rule.IPProtocol,
			IPRanges:         append([]*svcapitypes.IPRange(nil), rule.IPRanges...),
			IPv6Ranges:       append([]*svcapitypes.IPv6Range(nil), rule.IPv6Ranges...),
			PrefixListIDs:    append([]*svcapitypes.PrefixListID(nil), rule.PrefixListIDs...),
			UserIDGroupPairs: append([]*svcapitypes.UserIDGroupPair(nil), rule.UserIDGroupPairs...),
		}
		byKey[key] = merged
		order = append(order, key)
	}

	out := make([]*svcapitypes.IPPermission, 0, len(order))
	for _, key := range order {
		rule := byKey[key]
		dedupeGrants(rule)
		sortGrants(rule)
		out = append(out, rule)
	}
	// Sort by aggregation key (unique after aggregation) so read-back ordering
	// never drives a diff.
	sort.Slice(out, func(i, j int) bool {
		return ruleAggregationKey(out[i]) < ruleAggregationKey(out[j])
	})
	return out
}

// canonicalizeGroupPair normalises a single UserIDGroupPair (on a copy).
func canonicalizeGroupPair(
	pair *svcapitypes.UserIDGroupPair,
	selfID string,
	ownerAccountID string,
) {
	if pair == nil {
		return
	}
	// GroupRef/VPCRef are spec-only wrappers ResolveReferences turns into
	// concrete IDs before the delta and AWS never returns; drop them so they
	// never drive a diff. GroupID is assumed resolved (referencesResolved
	// defers sync until it is).
	pair.GroupRef = nil
	pair.VPCRef = nil

	// VPCID, PeeringStatus and VPCPeeringConnectionID are read-only: EC2 derives
	// them from the referenced group and ignores any spec value (verified against
	// the live API), so clear them on the copy to keep an AWS-filled cross-VPC
	// read-back from churning against an omitted spec value.
	pair.VPCID = nil
	pair.PeeringStatus = nil
	pair.VPCPeeringConnectionID = nil

	// Self-reference: AWS returns the SG's own GroupID on read-back while the
	// spec shorthand omits the group, so strip a self GroupID to converge both
	// sides.
	if pair.GroupID != nil && *pair.GroupID == selfID {
		pair.GroupID = nil
	}

	// GroupName is left untouched: AWS never returns it on read-back (it resolves
	// names to a GroupID), and by-name references only work in a default VPC. A
	// bare-GroupName reference therefore can't converge and will diff every
	// reconcile -- an accepted trade-off for a rare, default-VPC-only pattern.

	// AWS fills UserID with the owner account for same-account grants; clear it.
	// Cross-account grants (UserID != owner) are kept -- the account identifies
	// the referenced group.
	if pair.UserID != nil && *pair.UserID == ownerAccountID {
		pair.UserID = nil
	}
}

// ruleAggregationKey returns the key AWS aggregates IpPermissions by:
// protocol plus the (from, to) port range.
func ruleAggregationKey(rule *svcapitypes.IPPermission) string {
	proto := ""
	if rule.IPProtocol != nil {
		proto = *rule.IPProtocol
	}
	from := "nil"
	if rule.FromPort != nil {
		from = strconv.FormatInt(*rule.FromPort, 10)
	}
	to := "nil"
	if rule.ToPort != nil {
		to = strconv.FormatInt(*rule.ToPort, 10)
	}
	return proto + "/" + from + "/" + to
}

// dedupeGrants drops each grant of rule that equals an earlier one. AWS keeps
// one rule per source, so a source listed twice is one rule.
func dedupeGrants(rule *svcapitypes.IPPermission) {
	rule.IPRanges = uniqueGrants(rule.IPRanges)
	rule.IPv6Ranges = uniqueGrants(rule.IPv6Ranges)
	rule.PrefixListIDs = uniqueGrants(rule.PrefixListIDs)
	rule.UserIDGroupPairs = uniqueGrants(rule.UserIDGroupPairs)
}

// uniqueGrants returns grants without each grant whose JSON form equals an
// earlier one's.
func uniqueGrants[T any](grants []T) []T {
	var unique []T
	seen := map[string]bool{}
	for _, g := range grants {
		key, _ := json.Marshal(g)
		if !seen[string(key)] {
			seen[string(key)] = true
			unique = append(unique, g)
		}
	}
	return unique
}

// sortGrants deterministically orders a rule's grant collections so read-back
// ordering never drives a diff. Sort keys are nil-safe (defensive; the schema
// and setters never emit nil elements).
func sortGrants(rule *svcapitypes.IPPermission) {
	if rule == nil {
		return
	}
	sort.Slice(rule.IPRanges, func(i, j int) bool {
		return ipRangeSortKey(rule.IPRanges[i]) < ipRangeSortKey(rule.IPRanges[j])
	})
	sort.Slice(rule.IPv6Ranges, func(i, j int) bool {
		return ipv6RangeSortKey(rule.IPv6Ranges[i]) < ipv6RangeSortKey(rule.IPv6Ranges[j])
	})
	sort.Slice(rule.PrefixListIDs, func(i, j int) bool {
		return prefixListIDSortKey(rule.PrefixListIDs[i]) < prefixListIDSortKey(rule.PrefixListIDs[j])
	})
	sort.Slice(rule.UserIDGroupPairs, func(i, j int) bool {
		return userIDGroupPairSortKey(rule.UserIDGroupPairs[i]) <
			userIDGroupPairSortKey(rule.UserIDGroupPairs[j])
	})
}

// ipRangeSortKey builds a nil-safe stable sort key for an IPv4 CIDR grant.
func ipRangeSortKey(r *svcapitypes.IPRange) string {
	if r == nil {
		return ""
	}
	return derefStr(r.CIDRIP)
}

// ipv6RangeSortKey builds a nil-safe stable sort key for an IPv6 CIDR grant.
func ipv6RangeSortKey(r *svcapitypes.IPv6Range) string {
	if r == nil {
		return ""
	}
	return derefStr(r.CIDRIPv6)
}

// prefixListIDSortKey builds a nil-safe stable sort key for a prefix-list grant.
func prefixListIDSortKey(p *svcapitypes.PrefixListID) string {
	if p == nil {
		return ""
	}
	return derefStr(p.PrefixListID)
}

// userIDGroupPairSortKey builds a stable sort key for a group pair from the
// fields that identify it.
func userIDGroupPairSortKey(pair *svcapitypes.UserIDGroupPair) string {
	if pair == nil {
		return ""
	}
	return derefStr(pair.GroupID) + "/" + derefStr(pair.UserID) + "/" +
		derefStr(pair.GroupName)
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// syncSGRules analyzes desired and latest (if any)
// resources and executes API calls to Create/Delete
// rules in order to achieve desired state.
func (rm *resourceManager) syncSGRules(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.syncSGRules")
	defer func() { exit(err) }()

	// AWS keeps one rule per source (an IPv4 or IPv6 CIDR, a prefix list or a
	// security group) on a protocol and port range, and returns every source on
	// that port range as one permission. So the sync splits both sides into one
	// permission per source, matches the sources by the canonical form
	// customPostCompare compares, and revokes or authorizes only the sources
	// that differ. Revoking a whole permission would also drop, until the
	// authorize that follows, every source on its port range that both sides
	// still allow. The values sent to AWS are the raw ones the user declared or
	// AWS returned, which AWS then normalises server-side.
	var latestIngress, latestEgress []*svcapitypes.IPPermission
	if latest != nil {
		latestIngress, latestEgress = latest.ko.Spec.IngressRules, latest.ko.Spec.EgressRules
	}
	selfID, ownerAccountID := ruleIdentity(desired, latest)
	toAddIngress := missingGrants(desired.ko.Spec.IngressRules, latestIngress, selfID, ownerAccountID)
	toAddEgress := missingGrants(desired.ko.Spec.EgressRules, latestEgress, selfID, ownerAccountID)
	toDeleteIngress := missingGrants(latestIngress, desired.ko.Spec.IngressRules, selfID, ownerAccountID)
	toDeleteEgress := missingGrants(latestEgress, desired.ko.Spec.EgressRules, selfID, ownerAccountID)

	var ruleIDs map[bool]map[string]string
	if (len(toAddIngress) > 0 && len(toDeleteIngress) > 0) || (len(toAddEgress) > 0 && len(toDeleteEgress) > 0) {
		if ruleIDs, err = rm.getRuleIDs(ctx, latest, selfID, ownerAccountID); err != nil {
			return err
		}
	}
	ingress := planRuleSync(toAddIngress, toDeleteIngress, ruleIDs[false], selfID, ownerAccountID)
	egress := planRuleSync(toAddEgress, toDeleteEgress, ruleIDs[true], selfID, ownerAccountID)
	if n := ingress.noRuleID + egress.noRuleID; n > 0 {
		rlog.Debug("no rule ID found for changed rules, replacing them by revoke and authorize", "count", n)
	}

	// Revoke, then modify in place, then authorize. A rule changed in place (same
	// protocol, port range and source type, and found by rule ID) is never open in
	// its old and new form at once and never missing: if AWS rejects the modify it
	// keeps its old form, and a rejected authorize afterwards leaves its new form.
	// A description that is added, changed or cleared is such a change.
	// Every other change is still revoked before it is authorized, so a rejected
	// authorize leaves it revoked: a changed protocol, port range or source type,
	// a cross-account group, a protocol without ports, or a rule with no rule ID.
	if err = rm.deleteSecurityGroupRules(ctx, latest, ingress.revoke, egress.revoke); err != nil {
		return err
	}
	if err = rm.modifySecurityGroupRules(ctx, latest, append(ingress.modify, egress.modify...)); err != nil {
		return err
	}
	if err = rm.createSecurityGroupRules(ctx, desired, ingress.authorize, egress.authorize); err != nil {
		return err
	}

	return nil
}

// rulePlan is one direction's rule changes: revokes, in-place modifies and
// authorizes, plus how many removed rules had no rule ID to modify.
type rulePlan struct {
	revoke    []*svcapitypes.IPPermission
	modify    []ruleModify
	authorize []*svcapitypes.IPPermission
	noRuleID  int
}

// ruleModify changes the rule with ruleID in place into the grant to.
type ruleModify struct {
	ruleID string
	to     *svcapitypes.IPPermission
}

// planRuleSync pairs each removed grant with an added grant that
// ModifySecurityGroupRules can turn it into, first on the same source (a
// description change), then within the same protocol, port range and source
// type. A removed and an added grant sharing a source are never paired with
// other grants, so no modify asks for a source another rule still holds.
func planRuleSync(
	toAdd []*svcapitypes.IPPermission,
	toDelete []*svcapitypes.IPPermission,
	ruleIDs map[string]string,
	selfID string,
	ownerAccountID string,
) rulePlan {
	plan := rulePlan{}
	deleteUsed := make([]bool, len(toDelete))
	addUsed := make([]bool, len(toAdd))
	deleteIDs := make([]string, len(toDelete))
	for i, d := range toDelete {
		if len(toAdd) > 0 && modifiableGrant(d, ownerAccountID) {
			deleteIDs[i] = ruleIDs[grantKey(d, selfID, ownerAccountID)]
			if deleteIDs[i] == "" {
				plan.noRuleID++
			}
		}
	}
	pair := func(i, j int) {
		deleteUsed[i], addUsed[j] = true, true
		plan.modify = append(plan.modify, ruleModify{ruleID: deleteIDs[i], to: toAdd[j]})
	}
	canPair := func(i, j int) bool {
		return !deleteUsed[i] && !addUsed[j] && deleteIDs[i] != "" && modifiableGrant(toAdd[j], ownerAccountID)
	}

	// Pass 1: same source, only the description differs.
	for j, a := range toAdd {
		for i, d := range toDelete {
			if canPair(i, j) && sourceKey(d, selfID, ownerAccountID) == sourceKey(a, selfID, ownerAccountID) {
				pair(i, j)
				break
			}
		}
	}

	// Pass 2: same bucket, in grantKey order, skipping sources held on both sides.
	shared := map[string]bool{}
	for i, d := range toDelete {
		if !deleteUsed[i] {
			shared[sourceKey(d, selfID, ownerAccountID)] = true
		}
	}
	for j, a := range toAdd {
		if !addUsed[j] && shared[sourceKey(a, selfID, ownerAccountID)] {
			addUsed[j] = true
			plan.authorize = append(plan.authorize, a)
			for i, d := range toDelete {
				if !deleteUsed[i] && sourceKey(d, selfID, ownerAccountID) == sourceKey(a, selfID, ownerAccountID) {
					deleteUsed[i] = true
					plan.revoke = append(plan.revoke, d)
				}
			}
		}
	}
	addOrder := sortedByGrantKey(toAdd, selfID, ownerAccountID)
	deleteOrder := sortedByGrantKey(toDelete, selfID, ownerAccountID)
	for _, j := range addOrder {
		for _, i := range deleteOrder {
			if canPair(i, j) && bucketKey(toDelete[i], selfID, ownerAccountID) == bucketKey(toAdd[j], selfID, ownerAccountID) {
				pair(i, j)
				break
			}
		}
	}

	for i, d := range toDelete {
		if !deleteUsed[i] {
			plan.revoke = append(plan.revoke, d)
		}
	}
	for j, a := range toAdd {
		if !addUsed[j] {
			plan.authorize = append(plan.authorize, a)
		}
	}
	return plan
}

// modifiableGrant reports whether ModifySecurityGroupRules can express grant:
// a port-carrying protocol with both ports set, and one source that is a CIDR,
// a prefix list, or a same-account group referenced by ID (or itself).
func modifiableGrant(grant *svcapitypes.IPPermission, ownerAccountID string) bool {
	c := canonicalGrant(grant, "", ownerAccountID)
	if c == nil || c.IPProtocol == nil || c.FromPort == nil || c.ToPort == nil {
		return false
	}
	if _, ok := portCarryingProtocols[*c.IPProtocol]; !ok {
		return false
	}
	if sourceType(c) != "group" {
		return sourceType(c) != ""
	}
	p := c.UserIDGroupPairs[0]
	return p.GroupName == nil && p.UserID == nil
}

// canonicalGrant returns a one-source grant in the form grantKey compares.
func canonicalGrant(grant *svcapitypes.IPPermission, selfID string, ownerAccountID string) *svcapitypes.IPPermission {
	canonical := canonicalizeRuleList([]*svcapitypes.IPPermission{grant.DeepCopy()}, selfID, ownerAccountID)
	if len(canonical) != 1 {
		return nil
	}
	return canonical[0]
}

// sourceType names the kind of source a one-source grant has, or "" for none.
func sourceType(grant *svcapitypes.IPPermission) string {
	switch {
	case len(grant.IPRanges) == 1:
		return "ipv4"
	case len(grant.IPv6Ranges) == 1:
		return "ipv6"
	case len(grant.PrefixListIDs) == 1:
		return "prefix"
	case len(grant.UserIDGroupPairs) == 1:
		return "group"
	}
	return ""
}

// grantDescription returns a one-source grant's description.
func grantDescription(grant *svcapitypes.IPPermission) *string {
	switch {
	case len(grant.IPRanges) == 1:
		return grant.IPRanges[0].Description
	case len(grant.IPv6Ranges) == 1:
		return grant.IPv6Ranges[0].Description
	case len(grant.PrefixListIDs) == 1:
		return grant.PrefixListIDs[0].Description
	case len(grant.UserIDGroupPairs) == 1:
		return grant.UserIDGroupPairs[0].Description
	}
	return nil
}

// sourceKey is grantKey without the description.
func sourceKey(grant *svcapitypes.IPPermission, selfID string, ownerAccountID string) string {
	g := grant.DeepCopy()
	for _, r := range g.IPRanges {
		r.Description = nil
	}
	for _, r := range g.IPv6Ranges {
		r.Description = nil
	}
	for _, l := range g.PrefixListIDs {
		l.Description = nil
	}
	for _, p := range g.UserIDGroupPairs {
		p.Description = nil
	}
	return grantKey(g, selfID, ownerAccountID)
}

// bucketKey is the protocol, port range and source type of a one-source grant.
func bucketKey(grant *svcapitypes.IPPermission, selfID string, ownerAccountID string) string {
	c := canonicalGrant(grant, selfID, ownerAccountID)
	if c == nil {
		return ""
	}
	return ruleAggregationKey(c) + "|" + sourceType(c)
}

// sortedByGrantKey returns the indexes of grants in grantKey order.
func sortedByGrantKey(grants []*svcapitypes.IPPermission, selfID string, ownerAccountID string) []int {
	keys := make([]string, len(grants))
	order := make([]int, len(grants))
	for i, g := range grants {
		keys[i] = grantKey(g, selfID, ownerAccountID)
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return keys[order[a]] < keys[order[b]] })
	return order
}

// getRuleIDs reads the group's rules and maps each to its rule ID, keyed by
// direction (true for egress) and grantKey.
func (rm *resourceManager) getRuleIDs(
	ctx context.Context,
	r *resource,
	selfID string,
	ownerAccountID string,
) (ids map[bool]map[string]string, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.getRuleIDs")
	defer func() { exit(err) }()

	input := &svcsdk.DescribeSecurityGroupRulesInput{
		Filters: []svcsdktypes.Filter{{Name: aws.String("group-id"), Values: []string{*r.ko.Status.ID}}},
	}
	var rules []svcsdktypes.SecurityGroupRule
	for {
		resp, err := rm.sdkapi.DescribeSecurityGroupRules(ctx, input)
		rm.metrics.RecordAPICall("READ_MANY", "DescribeSecurityGroupRules", err)
		if err != nil {
			return nil, err
		}
		rules = append(rules, resp.SecurityGroupRules...)
		if resp.NextToken == nil || *resp.NextToken == "" {
			break
		}
		input.NextToken = resp.NextToken
	}
	return ruleIDsByGrant(rules, selfID, ownerAccountID), nil
}

// ruleIDsByGrant maps each rule to its ID, keyed by direction (true for
// egress) and the grantKey of the rule as a one-source grant.
func ruleIDsByGrant(
	rules []svcsdktypes.SecurityGroupRule,
	selfID string,
	ownerAccountID string,
) map[bool]map[string]string {
	ids := map[bool]map[string]string{false: {}, true: {}}
	for _, r := range rules {
		if r.SecurityGroupRuleId == nil {
			continue
		}
		g := &svcapitypes.IPPermission{IPProtocol: r.IpProtocol, FromPort: int32To64(r.FromPort), ToPort: int32To64(r.ToPort)}
		switch {
		case r.CidrIpv4 != nil:
			g.IPRanges = []*svcapitypes.IPRange{{CIDRIP: r.CidrIpv4, Description: r.Description}}
		case r.CidrIpv6 != nil:
			g.IPv6Ranges = []*svcapitypes.IPv6Range{{CIDRIPv6: r.CidrIpv6, Description: r.Description}}
		case r.PrefixListId != nil:
			g.PrefixListIDs = []*svcapitypes.PrefixListID{{PrefixListID: r.PrefixListId, Description: r.Description}}
		case r.ReferencedGroupInfo != nil:
			g.UserIDGroupPairs = []*svcapitypes.UserIDGroupPair{{
				GroupID: r.ReferencedGroupInfo.GroupId, UserID: r.ReferencedGroupInfo.UserId, Description: r.Description,
			}}
		default:
			continue
		}
		ids[aws.ToBool(r.IsEgress)][grantKey(g, selfID, ownerAccountID)] = *r.SecurityGroupRuleId
	}
	return ids
}

func int32To64(v *int32) *int64 {
	if v == nil {
		return nil
	}
	n := int64(*v)
	return &n
}

// modifySecurityGroupRules changes each rule in place into its new grant.
func (rm *resourceManager) modifySecurityGroupRules(
	ctx context.Context,
	r *resource,
	modifies []ruleModify,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.modifySecurityGroupRules")
	defer func() { exit(err) }()

	updates := make([]svcsdktypes.SecurityGroupRuleUpdate, 0, len(modifies))
	for _, m := range modifies {
		updates = append(updates, svcsdktypes.SecurityGroupRuleUpdate{
			SecurityGroupRuleId: aws.String(m.ruleID),
			SecurityGroupRule:   newSecurityGroupRuleRequest(m.to, r.ko.Status.ID),
		})
	}
	// Sent in batches of 1000, like authorize and revoke.
	for i := 0; i < len(updates); i += 1000 {
		end := min(i+1000, len(updates))
		_, err = rm.sdkapi.ModifySecurityGroupRules(ctx, &svcsdk.ModifySecurityGroupRulesInput{
			GroupId:            r.ko.Status.ID,
			SecurityGroupRules: updates[i:end],
		})
		rm.metrics.RecordAPICall("UPDATE", "ModifySecurityGroupRules", err)
		if err != nil {
			return err
		}
	}
	return nil
}

// newSecurityGroupRuleRequest builds the whole rule Modify replaces a rule
// with from a grant planRuleSync accepted; a self-reference gets selfID.
// Unlike Authorize, Modify rejects a CIDR with host bits set
// (InvalidParameterValue: "CIDR block ... is not in canonical form"), so the
// CIDR and protocol are sent in the canonical form AWS stores them in.
func newSecurityGroupRuleRequest(grant *svcapitypes.IPPermission, selfID *string) *svcsdktypes.SecurityGroupRuleRequest {
	req := &svcsdktypes.SecurityGroupRuleRequest{
		IpProtocol:  canonicalizeProtocol(grant.IPProtocol),
		FromPort:    int64To32(grant.FromPort),
		ToPort:      int64To32(grant.ToPort),
		Description: grantDescription(grant),
	}
	switch {
	case len(grant.IPRanges) == 1:
		req.CidrIpv4 = canonicalizeCIDR(grant.IPRanges[0].CIDRIP)
	case len(grant.IPv6Ranges) == 1:
		req.CidrIpv6 = canonicalizeCIDR(grant.IPv6Ranges[0].CIDRIPv6)
	case len(grant.PrefixListIDs) == 1:
		req.PrefixListId = grant.PrefixListIDs[0].PrefixListID
	case len(grant.UserIDGroupPairs) == 1:
		req.ReferencedGroupId = grant.UserIDGroupPairs[0].GroupID
		if req.ReferencedGroupId == nil {
			req.ReferencedGroupId = selfID
		}
	}
	return req
}

func int64To32(v *int64) *int32 {
	if v == nil {
		return nil
	}
	n := int32(*v)
	return &n
}

// ruleIdentity returns the security group ID and owner account that rule keys
// are built with, read from latest when there is one. Each is empty when not
// known yet.
func ruleIdentity(desired, latest *resource) (selfID string, ownerAccountID string) {
	r := desired
	if latest != nil {
		r = latest
	}
	if r.ko.Status.ACKResourceMetadata != nil && r.ko.Status.ACKResourceMetadata.OwnerAccountID != nil {
		ownerAccountID = string(*r.ko.Status.ACKResourceMetadata.OwnerAccountID)
	}
	return derefStr(r.ko.Status.ID), ownerAccountID
}

// missingGrants returns one permission per source in from that to does not
// allow on the same protocol and port range with the same description. Each
// returned permission keeps from's raw values. A permission with no source
// counts as one source and is returned whole.
func missingGrants(
	from []*svcapitypes.IPPermission,
	to []*svcapitypes.IPPermission,
	selfID string,
	ownerAccountID string,
) []*svcapitypes.IPPermission {
	seen := map[string]bool{}
	for _, grant := range splitGrants(to) {
		seen[grantKey(grant, selfID, ownerAccountID)] = true
	}
	missing := []*svcapitypes.IPPermission{}
	for _, grant := range splitGrants(from) {
		key := grantKey(grant, selfID, ownerAccountID)
		if !seen[key] {
			seen[key] = true
			missing = append(missing, grant)
		}
	}
	return missing
}

// splitGrants returns one permission per source in rules, with the protocol and
// port range of the permission it came from, and each permission that has no
// source as it is.
func splitGrants(rules []*svcapitypes.IPPermission) []*svcapitypes.IPPermission {
	grants := []*svcapitypes.IPPermission{}
	for _, p := range rules {
		if p == nil {
			continue
		}
		n := len(grants)
		for _, r := range p.IPRanges {
			grants = append(grants, &svcapitypes.IPPermission{
				IPProtocol: p.IPProtocol, FromPort: p.FromPort, ToPort: p.ToPort, IPRanges: []*svcapitypes.IPRange{r},
			})
		}
		for _, r := range p.IPv6Ranges {
			grants = append(grants, &svcapitypes.IPPermission{
				IPProtocol: p.IPProtocol, FromPort: p.FromPort, ToPort: p.ToPort, IPv6Ranges: []*svcapitypes.IPv6Range{r},
			})
		}
		for _, l := range p.PrefixListIDs {
			grants = append(grants, &svcapitypes.IPPermission{
				IPProtocol: p.IPProtocol, FromPort: p.FromPort, ToPort: p.ToPort, PrefixListIDs: []*svcapitypes.PrefixListID{l},
			})
		}
		for _, pair := range p.UserIDGroupPairs {
			grants = append(grants, &svcapitypes.IPPermission{
				IPProtocol: p.IPProtocol, FromPort: p.FromPort, ToPort: p.ToPort, UserIDGroupPairs: []*svcapitypes.UserIDGroupPair{pair},
			})
		}
		if len(grants) == n {
			grants = append(grants, p)
		}
	}
	return grants
}

// grantKey returns a permission from splitGrants in the canonical form
// customPostCompare compares, so two of them share a key when they allow the
// same source on the same protocol and port range with the same description.
func grantKey(grant *svcapitypes.IPPermission, selfID string, ownerAccountID string) string {
	canonical := canonicalizeRuleList([]*svcapitypes.IPPermission{grant.DeepCopy()}, selfID, ownerAccountID)
	key, _ := json.Marshal(canonical)
	return string(key)
}

// updateTagSpecificationsInCreateRequest adds
// Tags defined in the Spec to CreateSecurityGroupInput.TagSpecification
// and ensures the ResourceType is always set to 'security-group'
func updateTagSpecificationsInCreateRequest(r *resource,
	input *svcsdk.CreateSecurityGroupInput) {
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
		desiredTagSpecs.ResourceType = "security-group"
		desiredTagSpecs.Tags = requestedTags
		input.TagSpecifications = []svcsdktypes.TagSpecification{desiredTagSpecs}
	}
}

// createSecurityGroupRules takes a list of ingress and egress
// rules and attaches them to a SecurityGroup resource via
// AuthorizeSecurityGroup API calls
func (rm *resourceManager) createSecurityGroupRules(
	ctx context.Context,
	r *resource,
	ingress []*svcapitypes.IPPermission,
	egress []*svcapitypes.IPPermission,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.createSecurityGroupRules")
	defer func() { exit(err) }()

	ingressRules := []svcsdktypes.IpPermission{}

	// Authorize ingress rules
	for _, i := range ingress {
		ipInput, err := rm.newIPPermission(*i)
		if err != nil {
			return err
		}
		for j := range ipInput.UserIdGroupPairs {
			// If not provided, we need to default the security group ID and vpc ID.
			//
			// The newIPPermission function doesn't return nil UserIdGroupPair items. It is safe to
			// access them here.
			if ipInput.UserIdGroupPairs[j].GroupId == nil && ipInput.UserIdGroupPairs[j].GroupName == nil {
				ipInput.UserIdGroupPairs[j].GroupId = r.ko.Status.ID
			}
			if ipInput.UserIdGroupPairs[j].VpcId == nil {
				ipInput.UserIdGroupPairs[j].VpcId = r.ko.Spec.VPCID
			}
		}
		ingressRules = append(ingressRules, *ipInput)
	}

	// API can only handle 1000 rules at a time. Send in batches of 1000.
	for i := 0; i < len(ingressRules); i += 1000 {
		end := i + 1000
		if end > len(ingressRules) {
			end = len(ingressRules)
		}
		req := &svcsdk.AuthorizeSecurityGroupIngressInput{
			GroupId:       r.ko.Status.ID,
			IpPermissions: ingressRules[i:end],
		}
		_, err = rm.sdkapi.AuthorizeSecurityGroupIngress(ctx, req)
		rm.metrics.RecordAPICall("CREATE", "AuthorizeSecurityGroupIngress", err)
		if err != nil {
			return err
		}
	}

	egressRules := []svcsdktypes.IpPermission{}
	// Authorize egress rules
	for _, e := range egress {
		ipInput, err := rm.newIPPermission(*e)
		if err != nil {
			return err
		}
		for j := range ipInput.UserIdGroupPairs {
			// If not provided, we need to default the security group ID and vpc ID.
			//
			// The newIPPermission function doesn't return nil UserIdGroupPair items. It is safe to
			// access them here.
			if ipInput.UserIdGroupPairs[j].GroupId == nil && ipInput.UserIdGroupPairs[j].GroupName == nil {
				ipInput.UserIdGroupPairs[j].GroupId = r.ko.Status.ID
			}
			if ipInput.UserIdGroupPairs[j].VpcId == nil {
				ipInput.UserIdGroupPairs[j].VpcId = r.ko.Spec.VPCID
			}
		}
		egressRules = append(egressRules, *ipInput)
	}

	// API can only handle 1000 rules at a time. Send in batches of 1000.
	for i := 0; i < len(egressRules); i += 1000 {
		end := i + 1000
		if end > len(egressRules) {
			end = len(egressRules)
		}
		req := &svcsdk.AuthorizeSecurityGroupEgressInput{
			GroupId:       r.ko.Status.ID,
			IpPermissions: egressRules[i:end],
		}
		_, err = rm.sdkapi.AuthorizeSecurityGroupEgress(ctx, req)
		rm.metrics.RecordAPICall("CREATE", "AuthorizeSecurityGroupEgress", err)
		if err != nil {
			return err
		}
	}

	return err
}

// deleteDefaultSecurityGroupRule deletes the default
// egress rule that is attached to a SecurityGroup upon creation.
// The rule is set explicitly (without helpers); otherwise, the quotes
// around IpProtocol value will not be set properly
func (rm *resourceManager) deleteDefaultSecurityGroupRule(
	ctx context.Context,
	r *resource,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.deleteDefaultSecurityGroupRule")
	defer func() { exit(err) }()

	ipRange := svcsdktypes.IpRange{
		CidrIp: toStrPtr("0.0.0.0/0"),
	}
	input := svcsdktypes.IpPermission{
		FromPort:   aws.Int32(-1),
		ToPort:     aws.Int32(-1),
		IpProtocol: toStrPtr("-1"),
		IpRanges:   []svcsdktypes.IpRange{ipRange},
	}
	req := &svcsdk.RevokeSecurityGroupEgressInput{
		GroupId:       r.ko.Status.ID,
		IpPermissions: []svcsdktypes.IpPermission{input},
	}
	_, err = rm.sdkapi.RevokeSecurityGroupEgress(ctx, req)
	rm.metrics.RecordAPICall("DELETE", "RevokeSecurityGroupEgress", err)
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) {
			switch apiErr.ErrorCode() {
			case "InvalidPermission.NotFound":
				return
			}
		}
		return err
	}

	return err
}

// deleteSecurityGroupRules takes a list of ingress and egress
// rules and removes them from a SecurityGroup resource via
// RevokeSecurityGroup API calls
func (rm *resourceManager) deleteSecurityGroupRules(
	ctx context.Context,
	r *resource,
	ingress []*svcapitypes.IPPermission,
	egress []*svcapitypes.IPPermission,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.deleteSecurityGroupRules")
	defer func() { exit(err) }()

	// Revoke ingress rules
	ingressRules := []svcsdktypes.IpPermission{}
	for _, i := range ingress {
		ipInput, err := rm.newIPPermission(*i)
		if err != nil {
			return err
		}
		for j := range ipInput.UserIdGroupPairs {
			// If not provided, we need to default the security group ID and vpc ID.
			//
			// The newIPPermission function doesn't return nil UserIdGroupPair items. It is safe to
			// access them here.
			if ipInput.UserIdGroupPairs[j].GroupId == nil && ipInput.UserIdGroupPairs[j].GroupName == nil {
				ipInput.UserIdGroupPairs[j].GroupId = r.ko.Status.ID
			}
			if ipInput.UserIdGroupPairs[j].VpcId == nil {
				ipInput.UserIdGroupPairs[j].VpcId = r.ko.Spec.VPCID
			}
		}
		ingressRules = append(ingressRules, *ipInput)
	}

	// API can only handle 1000 rules at a time. Send in batches of 1000.
	for i := 0; i < len(ingressRules); i += 1000 {
		end := i + 1000
		if end > len(ingressRules) {
			end = len(ingressRules)
		}
		req := &svcsdk.RevokeSecurityGroupIngressInput{
			GroupId:       r.ko.Status.ID,
			IpPermissions: ingressRules[i:end],
		}
		_, err = rm.sdkapi.RevokeSecurityGroupIngress(ctx, req)
		rm.metrics.RecordAPICall("DELETE", "RevokeSecurityGroupIngress", err)
		if err != nil {
			return err
		}
	}

	// Revoke egress rules
	egressRules := []svcsdktypes.IpPermission{}
	for _, e := range egress {
		ipInput, err := rm.newIPPermission(*e)
		if err != nil {
			return err
		}
		for j := range ipInput.UserIdGroupPairs {
			// If not provided, we need to default the security group ID and vpc ID.
			//
			// The newIPPermission function doesn't return nil UserIdGroupPair items. It is safe to
			// access them here.
			if ipInput.UserIdGroupPairs[j].GroupId == nil && ipInput.UserIdGroupPairs[j].GroupName == nil {
				ipInput.UserIdGroupPairs[j].GroupId = r.ko.Status.ID
			}
			if ipInput.UserIdGroupPairs[j].VpcId == nil {
				ipInput.UserIdGroupPairs[j].VpcId = r.ko.Spec.VPCID
			}
		}
		egressRules = append(egressRules, *ipInput)
	}

	// API can only handle 1000 rules at a time. Send in batches of 1000.
	for i := 0; i < len(egressRules); i += 1000 {
		end := i + 1000
		if end > len(egressRules) {
			end = len(egressRules)
		}
		req := &svcsdk.RevokeSecurityGroupEgressInput{
			GroupId:       r.ko.Status.ID,
			IpPermissions: egressRules[i:end],
		}
		_, err = rm.sdkapi.RevokeSecurityGroupEgress(ctx, req)
		rm.metrics.RecordAPICall("DELETE", "RevokeSecurityGroupEgress", err)
		if err != nil {
			return err
		}
	}

	return err
}

// customUpdateSecurityGroup updates IngressRules and/or
// EgressRules, if a delta be detected between resources.
func (rm *resourceManager) customUpdateSecurityGroup(
	ctx context.Context,
	desired *resource,
	latest *resource,
	delta *ackcompare.Delta,
) (updated *resource, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.customUpdateSecurityGroup")
	defer exit(err)

	// Default `updated` to `desired` because it is likely
	// EC2 `modify` APIs do NOT return output, only errors.
	// If the `modify` calls (i.e. `sync`) do NOT return
	// an error, then the update was successful and desired.Spec
	// (now updated.Spec) reflects the latest resource state.
	updated = rm.concreteResource(desired.DeepCopy())

	if delta.DifferentAt("Spec.IngressRules") || delta.DifferentAt("Spec.EgressRules") {
		if !rm.referencesResolved(updated) {
			ackcondition.SetSynced(updated, corev1.ConditionFalse, nil, nil)
			return updated, nil
		}

		if err := rm.syncSGRules(ctx, desired, latest); err != nil {
			return nil, err
		}
		// A ReadOne call for SecurityGroup Rules (NOT SecurityGroups)
		// is made to refresh Status.Rules with the recently-updated
		// data from the above `sync` call
		if rules, err := rm.getRules(ctx, desired); err != nil {
			return nil, err
		} else {
			updated.ko.Status.Rules = rules
		}
	}

	if delta.DifferentAt("Spec.Tags") {
		if err := tags.Sync(
			ctx, rm.sdkapi, rm.metrics, *latest.ko.Status.ID,
			desired.ko.Spec.Tags, latest.ko.Spec.Tags,
		); err != nil {
			return nil, err
		}
	}

	return updated, nil
}

func toStrPtr(str string) *string {
	return &str
}

func toInt64Ptr(integer int64) *int64 {
	return &integer
}

func (rm *resourceManager) getSecurityGroupID(
	ctx context.Context,
	r *resource,
) (id *string, err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.getSecurityGroupID")
	defer func() {
		exit(err)
	}()

	// Both name and VPC ID are required for safe lookup
	if r.ko.Spec.Name == nil || r.ko.Spec.VPCID == nil {
		return nil, nil
	}

	// Build filters for name and VPC ID
	filters := []svcsdktypes.Filter{
		{
			Name:   aws.String("group-name"),
			Values: []string{*r.ko.Spec.Name},
		},
		{
			Name:   aws.String("vpc-id"),
			Values: []string{*r.ko.Spec.VPCID},
		},
	}

	resp, err := rm.sdkapi.DescribeSecurityGroups(ctx, &svcsdk.DescribeSecurityGroupsInput{
		Filters: filters,
	})
	if err != nil {
		return nil, err
	}

	if resp == nil || len(resp.SecurityGroups) == 0 {
		return nil, nil
	}

	// Security group names are unique within a VPC, so there should be exactly one match
	return resp.SecurityGroups[0].GroupId, nil
}
