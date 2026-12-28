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

package vpc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

const modifyVpcTenancyResponse = `<ModifyVpcTenancyResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId><returnValue>true</returnValue></ModifyVpcTenancyResponse>`

// stubEC2Actions serves canned EC2 query API responses by action, records
// each request's form values, and answers any other action with an error.
func stubEC2Actions(t *testing.T, responses map[string]string) (*resourceManager, *[]url.Values) {
	t.Helper()
	calls := &[]url.Values{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		*calls = append(*calls, form)
		resp, ok := responses[form.Get("Action")]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `<Response><Errors><Error><Code>Unexpected</Code><Message>unexpected call</Message></Error></Errors></Response>`)
			return
		}
		_, _ = io.WriteString(w, resp)
	}))
	t.Cleanup(srv.Close)
	return &resourceManager{
		sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
		metrics: ackmetrics.NewMetrics("ec2"),
	}, calls
}

func vpcWithTenancy(tenancy *string) *resource {
	return &resource{ko: &svcapitypes.VPC{
		Spec:   svcapitypes.VPCSpec{InstanceTenancy: tenancy},
		Status: svcapitypes.VPCStatus{VPCID: aws.String("vpc-123")},
	}}
}

func tenancyDelta(desired, latest *resource) *ackcompare.Delta {
	delta := ackcompare.NewDelta()
	delta.Add("Spec.InstanceTenancy", desired.ko.Spec.InstanceTenancy, latest.ko.Spec.InstanceTenancy)
	return delta
}

func TestCustomUpdateVPC_ChangesTenancyToDefault(t *testing.T) {
	rm, calls := stubEC2Actions(t, map[string]string{"ModifyVpcTenancy": modifyVpcTenancyResponse})
	desired := vpcWithTenancy(aws.String("default"))
	latest := vpcWithTenancy(aws.String("dedicated"))

	updated, err := rm.customUpdateVPC(context.Background(), desired, latest, tenancyDelta(desired, latest))

	require.NoError(t, err)
	require.Len(t, *calls, 1)
	assert.Equal(t, "ModifyVpcTenancy", (*calls)[0].Get("Action"))
	assert.Equal(t, "vpc-123", (*calls)[0].Get("VpcId"))
	assert.Equal(t, "default", (*calls)[0].Get("InstanceTenancy"))
	assert.Equal(t, "default", *updated.ko.Spec.InstanceTenancy)
}

func TestCustomUpdateVPC_TenancyCanOnlyBecomeDefault(t *testing.T) {
	for _, tenancy := range []string{"dedicated", "host"} {
		t.Run(tenancy, func(t *testing.T) {
			rm, calls := stubEC2Actions(t, nil)
			desired := vpcWithTenancy(aws.String(tenancy))
			latest := vpcWithTenancy(aws.String("default"))

			_, err := rm.customUpdateVPC(context.Background(), desired, latest, tenancyDelta(desired, latest))

			require.Error(t, err)
			var terminal *ackerr.TerminalError
			assert.True(t, errors.As(err, &terminal), "want a terminal error, got %v", err)
			assert.Contains(t, err.Error(), tenancy)
			assert.Empty(t, *calls)
		})
	}
}

func TestCustomUpdateVPC_UnsetTenancyIsNotManaged(t *testing.T) {
	rm, calls := stubEC2Actions(t, nil)
	desired := vpcWithTenancy(nil)
	latest := vpcWithTenancy(aws.String("dedicated"))

	_, err := rm.customUpdateVPC(context.Background(), desired, latest, tenancyDelta(desired, latest))

	require.NoError(t, err)
	assert.Empty(t, *calls)
}

func TestCustomUpdateVPC_TenancyAPIError(t *testing.T) {
	rm, calls := stubEC2Actions(t, nil)
	desired := vpcWithTenancy(aws.String("default"))
	latest := vpcWithTenancy(aws.String("dedicated"))

	_, err := rm.customUpdateVPC(context.Background(), desired, latest, tenancyDelta(desired, latest))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "Unexpected")
	require.Len(t, *calls, 1)
}

func TestCustomUpdateVPC_NoTenancyChangeMakesNoCall(t *testing.T) {
	rm, calls := stubEC2Actions(t, nil)
	desired := vpcWithTenancy(aws.String("dedicated"))
	latest := vpcWithTenancy(aws.String("dedicated"))

	_, err := rm.customUpdateVPC(context.Background(), desired, latest, ackcompare.NewDelta())

	require.NoError(t, err)
	assert.Empty(t, *calls)
}
