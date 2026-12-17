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

package capacity_reservation

import (
	"errors"
	"fmt"
	"testing"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	smithy "github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

func apiError(code string) error {
	// Wrapped, as the SDK returns it
	return fmt.Errorf("operation error EC2: CreateCapacityReservation: %w",
		&smithy.GenericAPIError{Code: code, Message: "message"})
}

func TestTerminalAWSError(t *testing.T) {
	rm := &resourceManager{}
	for code, want := range map[string]bool{
		// Codes AWS returns for invalid CreateCapacityReservation input
		"InvalidParameterValue":       true,
		"InvalidParameterCombination": true,
		"MissingParameter":            true,
		"Unsupported":                 true,
		// Codes that can succeed on a retry
		"InsufficientInstanceCapacity":          false,
		"ReservationCapacityExceeded":           false,
		"RequestLimitExceeded":                  false,
		"InvalidCapacityReservationId.NotFound": false,
	} {
		t.Run(code, func(t *testing.T) {
			assert.Equal(t, want, rm.terminalAWSError(apiError(code)))
		})
	}
	assert.False(t, rm.terminalAWSError(nil))
	assert.False(t, rm.terminalAWSError(errors.New("not an API error")))
}

func TestUpdateConditions_InvalidInputIsTerminal(t *testing.T) {
	rm := &resourceManager{}
	r := &resource{ko: &svcapitypes.CapacityReservation{}}

	updated, changed := rm.updateConditions(r, false, apiError("InvalidParameterValue"))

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
	}
	assert.Nil(t, recoverable)
}
