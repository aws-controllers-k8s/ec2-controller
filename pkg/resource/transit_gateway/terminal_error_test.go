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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	smithy "github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestTerminalAWSError(t *testing.T) {
	rm := &resourceManager{}
	for code, want := range map[string]bool{
		// Codes AWS returns for invalid CreateTransitGateway and
		// ModifyTransitGateway input
		"InvalidParameterValue": true,
		// Codes that can succeed on a retry. InvalidParameterCombination
		// can clear once the option is fixed outside ACK.
		"InvalidParameterCombination":      false,
		"IncorrectState":                   false,
		"RequestLimitExceeded":             false,
		"InvalidTransitGatewayID.NotFound": false,
	} {
		t.Run(code, func(t *testing.T) {
			// Wrapped, as the SDK returns it
			err := fmt.Errorf("operation error EC2: ModifyTransitGateway: %w",
				&smithy.GenericAPIError{Code: code, Message: "message"})
			assert.Equal(t, want, rm.terminalAWSError(err))
		})
	}
	assert.False(t, rm.terminalAWSError(nil))
	assert.False(t, rm.terminalAWSError(errors.New("not an API error")))
}

// An update AWS rejects with InvalidParameterValue is Terminal, not retried.
func TestCustomUpdateTransitGateway_InvalidInputIsTerminal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<Response><Errors><Error><Code>InvalidParameterValue</Code>` +
			`<Message>Value (Enable) for parameter DnsSupport is invalid.</Message></Error></Errors>` +
			`<RequestID>request-id</RequestID></Response>`))
	}))
	t.Cleanup(srv.Close)
	rm := &resourceManager{
		sdkapi: svcsdk.New(svcsdk.Options{
			Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{},
			RetryMaxAttempts: 1,
		}),
		metrics: ackmetrics.NewMetrics("ec2"),
	}
	options := awsOptions()
	options.DNSSupport = aws.String("Enable")
	desired := transitGateway("available", "", options)
	latest := transitGateway("available", "", awsOptions())

	_, err := rm.customUpdateTransitGateway(context.Background(), desired, latest, newResourceDelta(desired, latest))
	require.Error(t, err)
	updated, changed := rm.updateConditions(desired, false, err)

	assert.True(t, changed)
	var terminal, recoverable *ackv1alpha1.Condition
	for _, c := range updated.ko.Status.Conditions {
		switch c.Type {
		case ackv1alpha1.ConditionTypeTerminal:
			terminal = c
		case ackv1alpha1.ConditionTypeRecoverable:
			recoverable = c
		}
	}
	if assert.NotNil(t, terminal) {
		assert.Equal(t, corev1.ConditionTrue, terminal.Status)
		assert.Contains(t, aws.ToString(terminal.Message), "Value (Enable) for parameter DnsSupport is invalid.")
	}
	assert.Nil(t, recoverable)
}
