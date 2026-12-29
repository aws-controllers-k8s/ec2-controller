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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

func TestSdkDelete(t *testing.T) {
	for _, tc := range []struct {
		name         string
		unsuccessful string
		wantErr      string
	}{
		{
			name: "EC2 deletes the service configuration",
		},
		{
			name:         "EC2 does not delete the service configuration",
			unsuccessful: `<item><error><code>OperationNotPermitted</code><message>The service configuration cannot be deleted.</message></error><resourceId>vpce-svc-0123</resourceId></item>`,
			wantErr:      "api error OperationNotPermitted: The service configuration cannot be deleted.",
		},
		{
			name:         "EC2 does not delete the service configuration and gives no error",
			unsuccessful: `<item><resourceId>vpce-svc-0123</resourceId></item>`,
			wantErr:      "api error UnsuccessfulItem: EC2 did not delete vpce-svc-0123",
		},
		{
			name:         "EC2 no longer has the service configuration",
			unsuccessful: `<item><error><code>InvalidVpcEndpointService.NotFound</code><message>The VPC endpoint service does not exist.</message></error><resourceId>vpce-svc-0123</resourceId></item>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var form url.Values
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				form, _ = url.ParseQuery(string(body))
				_, _ = io.WriteString(w, `<DeleteVpcEndpointServiceConfigurationsResponse><unsuccessful>`+tc.unsuccessful+`</unsuccessful></DeleteVpcEndpointServiceConfigurationsResponse>`)
			}))
			t.Cleanup(srv.Close)
			rm := &resourceManager{
				sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
				metrics: ackmetrics.NewMetrics("ec2"),
			}
			ko := &svcapitypes.VPCEndpointServiceConfiguration{}
			ko.Status.ServiceID = aws.String("vpce-svc-0123")

			_, err := rm.sdkDelete(context.Background(), &resource{ko})

			assert.Equal(t, "vpce-svc-0123", form.Get("ServiceId.1"))
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestSdkUpdate(t *testing.T) {
	const nlb1, nlb2, nlb3 = "arn:nlb-1", "arn:nlb-2", "arn:nlb-3"
	const gwlb1, gwlb2 = "arn:gwlb-1", "arn:gwlb-2"
	type spec = svcapitypes.VPCEndpointServiceConfigurationSpec
	list := func(values ...string) []*string { return aws.StringSlice(values) }

	for _, tc := range []struct {
		name    string
		desired spec
		latest  spec
		// want holds the parameters of each expected request, without the
		// action, the version and the service ID
		want []url.Values
		// wantErr is the code of the error the server returns
		wantErr string
	}{
		{
			name:    "no change",
			desired: spec{NetworkLoadBalancerARNs: list(nlb1, nlb2), SupportedIPAddressTypes: list("ipv6", "ipv4"), PrivateDNSName: aws.String("a.example.com")},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb2, nlb1), SupportedIPAddressTypes: list("ipv4", "ipv6"), PrivateDNSName: aws.String("a.example.com")},
		},
		{
			name:    "network load balancer added",
			desired: spec{NetworkLoadBalancerARNs: list(nlb1, nlb2)},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb1)},
			want:    []url.Values{{"AddNetworkLoadBalancerArn.1": {nlb2}}},
		},
		{
			name:    "network load balancer removed",
			desired: spec{NetworkLoadBalancerARNs: list(nlb1)},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb1, nlb2)},
			want:    []url.Values{{"RemoveNetworkLoadBalancerArn.1": {nlb2}}},
		},
		{
			name:    "network load balancer removed while endpoints are connected",
			desired: spec{NetworkLoadBalancerARNs: list(nlb1)},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb1, nlb2)},
			want:    []url.Values{{"RemoveNetworkLoadBalancerArn.1": {nlb2}}},
			wantErr: "ExistingVpcEndpointConnections",
		},
		{
			name:    "network load balancer replaced",
			desired: spec{NetworkLoadBalancerARNs: list(nlb1, nlb3)},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb1, nlb2)},
			want:    []url.Values{{"AddNetworkLoadBalancerArn.1": {nlb3}, "RemoveNetworkLoadBalancerArn.1": {nlb2}}},
		},
		{
			name:    "gateway load balancer added",
			desired: spec{GatewayLoadBalancerARNs: list(gwlb1, gwlb2)},
			latest:  spec{GatewayLoadBalancerARNs: list(gwlb1)},
			want:    []url.Values{{"AddGatewayLoadBalancerArn.1": {gwlb2}}},
		},
		{
			name:    "gateway load balancer removed",
			desired: spec{GatewayLoadBalancerARNs: list(gwlb1)},
			latest:  spec{GatewayLoadBalancerARNs: list(gwlb1, gwlb2)},
			want:    []url.Values{{"RemoveGatewayLoadBalancerArn.1": {gwlb2}}},
		},
		{
			name:    "network load balancer unset and gateway load balancer set",
			desired: spec{GatewayLoadBalancerARNs: list(gwlb1)},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb1)},
			want:    []url.Values{{"AddGatewayLoadBalancerArn.1": {gwlb1}, "RemoveNetworkLoadBalancerArn.1": {nlb1}}},
		},
		{
			name:    "empty network load balancers",
			desired: spec{NetworkLoadBalancerARNs: list()},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb1)},
			want:    []url.Values{{"RemoveNetworkLoadBalancerArn.1": {nlb1}}},
		},
		{
			name:    "unset and empty load balancers are the same",
			desired: spec{NetworkLoadBalancerARNs: list(nlb1), GatewayLoadBalancerARNs: list()},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb1)},
		},
		{
			name:    "IP address type added",
			desired: spec{SupportedIPAddressTypes: list("ipv4", "ipv6")},
			latest:  spec{SupportedIPAddressTypes: list("ipv4")},
			want:    []url.Values{{"AddSupportedIpAddressType.1": {"ipv6"}}},
		},
		{
			name:    "IP address type removed",
			desired: spec{SupportedIPAddressTypes: list("ipv4")},
			latest:  spec{SupportedIPAddressTypes: list("ipv4", "ipv6")},
			want:    []url.Values{{"RemoveSupportedIpAddressType.1": {"ipv6"}}},
		},
		{
			name:    "IP address type replaced",
			desired: spec{SupportedIPAddressTypes: list("ipv6")},
			latest:  spec{SupportedIPAddressTypes: list("ipv4")},
			want:    []url.Values{{"AddSupportedIpAddressType.1": {"ipv6"}, "RemoveSupportedIpAddressType.1": {"ipv4"}}},
		},
		{
			name:   "unset IP address types keep the default of AWS",
			latest: spec{SupportedIPAddressTypes: list("ipv4")},
		},
		{
			name:    "empty IP address types keep the default of AWS",
			desired: spec{SupportedIPAddressTypes: list()},
			latest:  spec{SupportedIPAddressTypes: list("ipv4")},
		},
		{
			name:    "unset IP address types with another change",
			desired: spec{NetworkLoadBalancerARNs: list(nlb1, nlb2)},
			latest:  spec{NetworkLoadBalancerARNs: list(nlb1), SupportedIPAddressTypes: list("ipv4")},
			want:    []url.Values{{"AddNetworkLoadBalancerArn.1": {nlb2}}},
		},
		{
			name:    "private DNS name set",
			desired: spec{PrivateDNSName: aws.String("a.example.com")},
			want:    []url.Values{{"PrivateDnsName": {"a.example.com"}}},
		},
		{
			name:    "private DNS name changed",
			desired: spec{PrivateDNSName: aws.String("b.example.com")},
			latest:  spec{PrivateDNSName: aws.String("a.example.com")},
			want:    []url.Values{{"PrivateDnsName": {"b.example.com"}}},
		},
		{
			name:   "private DNS name removed",
			latest: spec{PrivateDNSName: aws.String("a.example.com")},
			want:   []url.Values{{"RemovePrivateDnsName": {"true"}}},
		},
		{
			name:    "private DNS name emptied",
			desired: spec{PrivateDNSName: aws.String("")},
			latest:  spec{PrivateDNSName: aws.String("a.example.com")},
			want:    []url.Values{{"RemovePrivateDnsName": {"true"}}},
		},
		{
			name:    "empty and unset private DNS names are the same",
			desired: spec{PrivateDNSName: aws.String("")},
		},
		{
			name:    "acceptance setting unchanged with another change",
			desired: spec{PrivateDNSName: aws.String("a.example.com"), AcceptanceRequired: aws.Bool(true)},
			latest:  spec{AcceptanceRequired: aws.Bool(true)},
			want:    []url.Values{{"PrivateDnsName": {"a.example.com"}}},
		},
		{
			name:    "private DNS name unchanged with another change",
			desired: spec{PrivateDNSName: aws.String("a.example.com"), AcceptanceRequired: aws.Bool(true)},
			latest:  spec{PrivateDNSName: aws.String("a.example.com"), AcceptanceRequired: aws.Bool(false)},
			want:    []url.Values{{"AcceptanceRequired": {"true"}}},
		},
		{
			name: "several fields at once",
			desired: spec{
				AcceptanceRequired:      aws.Bool(true),
				NetworkLoadBalancerARNs: list(nlb2, nlb3),
				SupportedIPAddressTypes: list("ipv4", "ipv6"),
				SupportedRegions:        list("us-west-2", "us-east-1"),
			},
			latest: spec{
				AcceptanceRequired:      aws.Bool(false),
				NetworkLoadBalancerARNs: list(nlb1),
				PrivateDNSName:          aws.String("a.example.com"),
				SupportedIPAddressTypes: list("ipv4"),
				SupportedRegions:        list("us-west-2"),
			},
			want: []url.Values{
				{"AddSupportedRegion.1": {"us-east-1"}},
				{
					"AcceptanceRequired":             {"true"},
					"AddNetworkLoadBalancerArn.1":    {nlb2},
					"AddNetworkLoadBalancerArn.2":    {nlb3},
					"RemoveNetworkLoadBalancerArn.1": {nlb1},
					"AddSupportedIpAddressType.1":    {"ipv6"},
					"RemovePrivateDnsName":           {"true"},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []url.Values
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				form, _ := url.ParseQuery(string(body))
				assert.Equal(t, "ModifyVpcEndpointServiceConfiguration", form.Get("Action"))
				assert.Equal(t, "vpce-svc-0123", form.Get("ServiceId"))
				form.Del("Action")
				form.Del("Version")
				form.Del("ServiceId")
				got = append(got, form)
				if tc.wantErr != "" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `<Response><Errors><Error><Code>`+tc.wantErr+`</Code></Error></Errors></Response>`)
					return
				}
				_, _ = io.WriteString(w, `<ModifyVpcEndpointServiceConfigurationResponse><return>true</return></ModifyVpcEndpointServiceConfigurationResponse>`)
			}))
			t.Cleanup(srv.Close)
			rm := &resourceManager{
				sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
				metrics: ackmetrics.NewMetrics("ec2"),
			}
			status := svcapitypes.VPCEndpointServiceConfigurationStatus{
				ServiceID:    aws.String("vpce-svc-0123"),
				ServiceState: aws.String("Available"),
			}
			desired := &resource{&svcapitypes.VPCEndpointServiceConfiguration{Spec: tc.desired, Status: status}}
			latest := &resource{&svcapitypes.VPCEndpointServiceConfiguration{Spec: tc.latest, Status: status}}

			updated, err := rm.sdkUpdate(context.Background(), desired, latest, newResourceDelta(desired, latest))

			assert.Equal(t, tc.want, got)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.desired, updated.ko.Spec)
		})
	}
}
