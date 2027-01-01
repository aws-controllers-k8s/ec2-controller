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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	ackerrors "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

// stubEC2 returns a resource manager whose EC2 client posts to a stub that
// answers every call with response, and the forms of the calls it got.
func stubEC2(t *testing.T, response string) (*resourceManager, *[]url.Values) {
	forms := &[]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		*forms = append(*forms, form)
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(srv.Close)
	return &resourceManager{
		sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
		metrics: ackmetrics.NewMetrics("ec2"),
	}, forms
}

func modifyResponse(state string) string {
	return `<ModifyTransitGatewayResponse><transitGateway><transitGatewayId>tgw-0123</transitGatewayId><state>` +
		state + `</state></transitGateway></ModifyTransitGatewayResponse>`
}

func transitGateway(state, description string, options *svcapitypes.TransitGatewayRequestOptions) *resource {
	ko := &svcapitypes.TransitGateway{}
	if description != "" {
		ko.Spec.Description = aws.String(description)
	}
	ko.Spec.Options = options
	ko.Status.TransitGatewayID = aws.String("tgw-0123")
	ko.Status.State = aws.String(state)
	return &resource{ko}
}

// awsOptions is what DescribeTransitGateways reports for a gateway created
// with AWS's defaults.
func awsOptions() *svcapitypes.TransitGatewayRequestOptions {
	return &svcapitypes.TransitGatewayRequestOptions{
		AmazonSideASN:                aws.Int64(64512),
		AutoAcceptSharedAttachments:  aws.String("disable"),
		DefaultRouteTableAssociation: aws.String("enable"),
		DefaultRouteTablePropagation: aws.String("enable"),
		DNSSupport:                   aws.String("enable"),
		MulticastSupport:             aws.String("disable"),
		VPNECMPSupport:               aws.String("enable"),
	}
}

func TestCustomUpdateTransitGateway(t *testing.T) {
	for _, tc := range []struct {
		name    string
		desired *resource
		latest  *resource
		// wantForm holds the ModifyTransitGateway parameters to check. A nil
		// value means the parameter must not be sent. A nil map means no
		// ModifyTransitGateway call at all.
		wantForm url.Values
	}{
		{
			name: "changed description and options are sent",
			desired: transitGateway("available", "after", &svcapitypes.TransitGatewayRequestOptions{
				AmazonSideASN:                aws.Int64(64513),
				AutoAcceptSharedAttachments:  aws.String("enable"),
				DefaultRouteTableAssociation: aws.String("disable"),
				DefaultRouteTablePropagation: aws.String("disable"),
				DNSSupport:                   aws.String("disable"),
				MulticastSupport:             aws.String("disable"),
				VPNECMPSupport:               aws.String("disable"),
			}),
			latest: transitGateway("available", "before", awsOptions()),
			wantForm: url.Values{
				"TransitGatewayId":                     {"tgw-0123"},
				"Description":                          {"after"},
				"Options.AmazonSideAsn":                {"64513"},
				"Options.AutoAcceptSharedAttachments":  {"enable"},
				"Options.DefaultRouteTableAssociation": {"disable"},
				"Options.DefaultRouteTablePropagation": {"disable"},
				"Options.DnsSupport":                   {"disable"},
				"Options.VpnEcmpSupport":               {"disable"},
			},
		},
		{
			name: "only the changed option is sent",
			desired: func() *resource {
				options := awsOptions()
				options.DNSSupport = aws.String("disable")
				options.TransitGatewayCIDRBlocks = aws.StringSlice([]string{"10.0.0.0/24"})
				return transitGateway("available", "same", options)
			}(),
			latest: func() *resource {
				options := awsOptions()
				options.TransitGatewayCIDRBlocks = aws.StringSlice([]string{"10.0.0.0/24"})
				return transitGateway("available", "same", options)
			}(),
			wantForm: url.Values{
				"Description":                           nil,
				"Options.DnsSupport":                    {"disable"},
				"Options.AmazonSideAsn":                 nil,
				"Options.AutoAcceptSharedAttachments":   nil,
				"Options.DefaultRouteTableAssociation":  nil,
				"Options.DefaultRouteTablePropagation":  nil,
				"Options.VpnEcmpSupport":                nil,
				"Options.AddTransitGatewayCidrBlocks.1": nil,
			},
		},
		{
			// AWS reports every option, but the spec sets only one. The others,
			// CIDR blocks included, are left as they are.
			name: "options the spec doesn't set are not sent",
			desired: transitGateway("available", "same", &svcapitypes.TransitGatewayRequestOptions{
				DNSSupport: aws.String("disable"),
			}),
			latest: func() *resource {
				options := awsOptions()
				options.TransitGatewayCIDRBlocks = aws.StringSlice([]string{"10.0.0.0/24"})
				return transitGateway("available", "same", options)
			}(),
			wantForm: url.Values{
				"Options.DnsSupport":                       {"disable"},
				"Options.AmazonSideAsn":                    nil,
				"Options.AutoAcceptSharedAttachments":      nil,
				"Options.DefaultRouteTableAssociation":     nil,
				"Options.DefaultRouteTablePropagation":     nil,
				"Options.VpnEcmpSupport":                   nil,
				"Options.RemoveTransitGatewayCidrBlocks.1": nil,
			},
		},
		{
			name: "CIDR blocks are added and removed",
			desired: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24", "10.0.2.0/24"}),
			}),
			latest: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24", "10.0.1.0/24"}),
			}),
			wantForm: url.Values{
				"Options.AddTransitGatewayCidrBlocks.1":    {"10.0.2.0/24"},
				"Options.AddTransitGatewayCidrBlocks.2":    nil,
				"Options.RemoveTransitGatewayCidrBlocks.1": {"10.0.1.0/24"},
				"Options.RemoveTransitGatewayCidrBlocks.2": nil,
			},
		},
		{
			name: "a CIDR block is added",
			desired: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24", "10.0.1.0/24"}),
			}),
			latest: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24"}),
			}),
			wantForm: url.Values{
				"Options.AddTransitGatewayCidrBlocks.1":    {"10.0.1.0/24"},
				"Options.AddTransitGatewayCidrBlocks.2":    nil,
				"Options.RemoveTransitGatewayCidrBlocks.1": nil,
			},
		},
		{
			name: "a CIDR block is removed",
			desired: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24"}),
			}),
			latest: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24", "10.0.1.0/24"}),
			}),
			wantForm: url.Values{
				"Options.AddTransitGatewayCidrBlocks.1":    nil,
				"Options.RemoveTransitGatewayCidrBlocks.1": {"10.0.1.0/24"},
				"Options.RemoveTransitGatewayCidrBlocks.2": nil,
			},
		},
		{
			name: "a new CIDR block listed twice is added once",
			desired: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.1.0/24", "10.0.1.0/24"}),
			}),
			latest: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24"}),
			}),
			wantForm: url.Values{
				"Options.AddTransitGatewayCidrBlocks.1":    {"10.0.1.0/24"},
				"Options.AddTransitGatewayCidrBlocks.2":    nil,
				"Options.RemoveTransitGatewayCidrBlocks.1": {"10.0.0.0/24"},
				"Options.RemoveTransitGatewayCidrBlocks.2": nil,
			},
		},
		{
			// AWS stores an IPv6 block in its canonical form.
			name: "an IPv6 CIDR block written differently from AWS's makes no call",
			desired: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"FD00:00AB::/64", "10.0.0.0/24"}),
			}),
			latest: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24", "fd00:ab::/64"}),
			}),
		},
		{
			// A new block is sent as the spec writes it, and an old one as AWS
			// does.
			name: "a changed IPv6 CIDR block is added and removed",
			desired: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"FD00:00AC::/64"}),
			}),
			latest: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"fd00:ab::/64"}),
			}),
			wantForm: url.Values{
				"Options.AddTransitGatewayCidrBlocks.1":    {"FD00:00AC::/64"},
				"Options.AddTransitGatewayCidrBlocks.2":    nil,
				"Options.RemoveTransitGatewayCidrBlocks.1": {"fd00:ab::/64"},
				"Options.RemoveTransitGatewayCidrBlocks.2": nil,
			},
		},
		{
			// AWS already has the block, so there's nothing to add.
			name: "a CIDR block listed twice makes no call",
			desired: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24", "10.0.0.0/24"}),
			}),
			latest: transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24"}),
			}),
		},
		{
			// A spec without options or a description leaves AWS's values
			// alone, even though the read-back differs from it.
			name:    "a spec without a description or options makes no call",
			desired: transitGateway("available", "", nil),
			latest:  transitGateway("available", "set outside ACK", awsOptions()),
		},
		{
			name: "CIDR blocks in another order make no call",
			desired: func() *resource {
				options := awsOptions()
				options.TransitGatewayCIDRBlocks = aws.StringSlice([]string{"10.0.1.0/24", "10.0.0.0/24"})
				return transitGateway("available", "same", options)
			}(),
			latest: func() *resource {
				options := awsOptions()
				options.TransitGatewayCIDRBlocks = aws.StringSlice([]string{"10.0.0.0/24", "10.0.1.0/24"})
				return transitGateway("available", "same", options)
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm, forms := stubEC2(t, modifyResponse("available"))

			_, err := rm.customUpdateTransitGateway(context.Background(), tc.desired, tc.latest, newResourceDelta(tc.desired, tc.latest))
			require.NoError(t, err)

			if tc.wantForm == nil {
				assert.Empty(t, *forms)
				return
			}
			require.Len(t, *forms, 1)
			form := (*forms)[0]
			assert.Equal(t, "ModifyTransitGateway", form.Get("Action"))
			for key, want := range tc.wantForm {
				assert.Equal(t, []string(want), form[key], key)
			}
		})
	}
}

// A gateway that's still modifying after the change is read back once it's
// available. AWS returns available for a gateway without attachments.
func TestCustomUpdateTransitGateway_RequeuesWhileModifying(t *testing.T) {
	for _, tc := range []struct {
		name        string
		response    string
		wantState   string
		wantRequeue bool
	}{
		{name: "available", response: modifyResponse("available"), wantState: "available"},
		{name: "modifying", response: modifyResponse("modifying"), wantState: "modifying", wantRequeue: true},
		{name: "no gateway in the response", response: `<ModifyTransitGatewayResponse/>`, wantState: "available", wantRequeue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm, forms := stubEC2(t, tc.response)
			desired := transitGateway("available", "after", nil)
			latest := transitGateway("available", "before", nil)

			updated, err := rm.customUpdateTransitGateway(context.Background(), desired, latest, newResourceDelta(desired, latest))

			require.Len(t, *forms, 1)
			assert.Equal(t, tc.wantState, *updated.ko.Status.State)
			if !tc.wantRequeue {
				assert.NoError(t, err)
				return
			}
			var requeue *ackrequeue.RequeueNeededAfter
			require.ErrorAs(t, err, &requeue)
			assert.Equal(t, ackrequeue.DefaultRequeueAfterDuration, requeue.Duration())
		})
	}
}

// AWS rejects ModifyTransitGateway while the gateway is still modifying from
// the last change, so the update waits for it to be available. Tags don't
// wait.
func TestCustomUpdateTransitGateway_WaitsUntilAvailable(t *testing.T) {
	for _, state := range []string{"modifying", "deleting"} {
		t.Run(state, func(t *testing.T) {
			rm, forms := stubEC2(t, `<CreateTagsResponse><return>true</return></CreateTagsResponse>`)
			desired := transitGateway("available", "after", nil)
			desired.ko.Spec.Tags = []*svcapitypes.Tag{{Key: aws.String("k"), Value: aws.String("v")}}
			latest := transitGateway(state, "before", nil)

			_, err := rm.customUpdateTransitGateway(context.Background(), desired, latest, newResourceDelta(desired, latest))

			var requeue *ackrequeue.RequeueNeededAfter
			require.ErrorAs(t, err, &requeue)
			assert.Equal(t, ackrequeue.DefaultRequeueAfterDuration, requeue.Duration())
			require.Len(t, *forms, 1)
			assert.Equal(t, "CreateTags", (*forms)[0].Get("Action"))
		})
	}
}

// ModifyTransitGateway can't change multicastSupport. The CRD rejects editing
// it, but not removing it and adding it back with another value, so the update
// stops with a terminal error before it changes anything else.
func TestCustomUpdateTransitGateway_MulticastSupportChangeIsTerminal(t *testing.T) {
	rm, forms := stubEC2(t, modifyResponse("available"))
	options := awsOptions()
	options.MulticastSupport = aws.String("enable")
	desired := transitGateway("available", "after", options)
	desired.ko.Spec.Tags = []*svcapitypes.Tag{{Key: aws.String("k"), Value: aws.String("v")}}
	latest := transitGateway("available", "before", awsOptions())

	_, err := rm.customUpdateTransitGateway(context.Background(), desired, latest, newResourceDelta(desired, latest))

	var terminal *ackerrors.TerminalError
	require.ErrorAs(t, err, &terminal)
	assert.Contains(t, err.Error(), `options.multicastSupport cannot be modified after the transit gateway is created, it is "disable"`)
	assert.Empty(t, *forms)
}

// A gateway AWS reports without multicastSupport isn't treated as changed.
func TestCustomUpdateTransitGateway_MulticastSupportNotReported(t *testing.T) {
	rm, forms := stubEC2(t, modifyResponse("available"))
	desired := transitGateway("available", "", awsOptions())
	options := awsOptions()
	options.MulticastSupport = nil
	latest := transitGateway("available", "", options)

	_, err := rm.customUpdateTransitGateway(context.Background(), desired, latest, newResourceDelta(desired, latest))

	require.NoError(t, err)
	assert.Empty(t, *forms)
}

// The CIDR blocks are compared as prefixes, so the delta doesn't report a
// difference AWS's read-back can never resolve.
func TestNewResourceDelta_TransitGatewayCIDRBlocks(t *testing.T) {
	for _, tc := range []struct {
		name            string
		desired, latest []string
		wantDifferent   bool
	}{
		{name: "same blocks", desired: []string{"10.0.0.0/24"}, latest: []string{"10.0.0.0/24"}},
		{name: "another order", desired: []string{"10.0.1.0/24", "10.0.0.0/24"}, latest: []string{"10.0.0.0/24", "10.0.1.0/24"}},
		{name: "IPv6 written differently", desired: []string{"FD00:00AB::/64"}, latest: []string{"fd00:ab::/64"}},
		{name: "a block listed twice", desired: []string{"10.0.0.0/24", "10.0.0.0/24"}, latest: []string{"10.0.0.0/24"}},
		{name: "the spec doesn't set them", latest: []string{"10.0.0.0/24"}},
		{name: "a block added", desired: []string{"10.0.0.0/24", "fd00:ac::/64"}, latest: []string{"10.0.0.0/24"}, wantDifferent: true},
		{name: "a block removed", desired: []string{"10.0.0.0/24"}, latest: []string{"10.0.0.0/24", "fd00:ab::/64"}, wantDifferent: true},
		{name: "another IPv6 prefix length", desired: []string{"fd00:ab::/56"}, latest: []string{"fd00:ab::/64"}, wantDifferent: true},
		{name: "a block that doesn't parse", desired: []string{"not-a-cidr"}, latest: []string{"10.0.0.0/24"}, wantDifferent: true},
		{name: "another block that doesn't parse", desired: []string{"not-a-cidr"}, latest: []string{"also-not-a-cidr"}, wantDifferent: true},
		{name: "the same block that doesn't parse", desired: []string{"not-a-cidr"}, latest: []string{"not-a-cidr"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desired := transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{})
			if tc.desired != nil {
				desired.ko.Spec.Options.TransitGatewayCIDRBlocks = aws.StringSlice(tc.desired)
			}
			latest := transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
				TransitGatewayCIDRBlocks: aws.StringSlice(tc.latest),
			})

			delta := newResourceDelta(desired, latest)

			assert.Equal(t, tc.wantDifferent, delta.DifferentAt("Spec.Options.TransitGatewayCIDRBlocks"))
		})
	}
}

// customPreCompare skips the CIDR blocks when either side has no options.
func TestNewResourceDelta_TransitGatewayWithoutOptions(t *testing.T) {
	desired := transitGateway("available", "", &svcapitypes.TransitGatewayRequestOptions{
		TransitGatewayCIDRBlocks: aws.StringSlice([]string{"10.0.0.0/24"}),
	})
	latest := transitGateway("available", "", nil)

	assert.True(t, newResourceDelta(desired, latest).DifferentAt("Spec.Options"))
	assert.True(t, newResourceDelta(latest, desired).DifferentAt("Spec.Options"))
}
