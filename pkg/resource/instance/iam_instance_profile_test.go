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

package instance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

const (
	profileAARN = "arn:aws:iam::123456789012:instance-profile/app/profile-a"
	profileBARN = "arn:aws:iam::123456789012:instance-profile/profile-b"
)

func profile(arn, name string) *svcapitypes.IAMInstanceProfileSpecification {
	p := &svcapitypes.IAMInstanceProfileSpecification{}
	if arn != "" {
		p.ARN = aws.String(arn)
	}
	if name != "" {
		p.Name = aws.String(name)
	}
	return p
}

func TestIAMInstanceProfileName(t *testing.T) {
	assert.Equal(t, "profile-a", iamInstanceProfileName(profileAARN))
	assert.Equal(t, "profile-b", iamInstanceProfileName(profileBARN))
	assert.Equal(t, "p", iamInstanceProfileName("arn:aws-us-gov:iam::123456789012:instance-profile/p"))
	assert.Equal(t, "", iamInstanceProfileName("arn:aws:iam::123456789012:role/profile-a"))
}

func TestIAMInstanceProfileMatches(t *testing.T) {
	tests := []struct {
		name string
		spec *svcapitypes.IAMInstanceProfileSpecification
		arn  *string
		want bool
	}{
		{"same name, profile with a path", profile("", "profile-a"), aws.String(profileAARN), true},
		{"different name", profile("", "profile-b"), aws.String(profileAARN), false},
		{"name that is only a suffix", profile("", "a"), aws.String(profileAARN), false},
		{"same ARN", profile(profileAARN, ""), aws.String(profileAARN), true},
		{"different ARN", profile(profileBARN, ""), aws.String(profileAARN), false},
		{"ARN and name both match", profile(profileAARN, "profile-a"), aws.String(profileAARN), true},
		{"ARN matches but name doesn't", profile(profileAARN, "profile-b"), aws.String(profileAARN), false},
		{"empty spec", profile("", ""), aws.String(profileAARN), false},
		{"no spec", nil, aws.String(profileAARN), false},
		{"no observed profile", profile("", "profile-a"), nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, iamInstanceProfileMatches(tt.spec, tt.arn))
		})
	}
}

func TestKeepIAMInstanceProfileSpec(t *testing.T) {
	observedA := profile(profileAARN, "")

	// Same profile by name: keep the spec's form, so there's no difference.
	spec := profile("", "profile-a")
	got := keepIAMInstanceProfileSpec(spec, observedA)
	assert.Equal(t, spec, got)
	assert.NotSame(t, spec, got)
	assert.Empty(t, newResourceDelta(&resource{&svcapitypes.Instance{Spec: svcapitypes.InstanceSpec{IAMInstanceProfile: spec}}},
		&resource{&svcapitypes.Instance{Spec: svcapitypes.InstanceSpec{IAMInstanceProfile: got}}}).Differences)

	// A different profile, or none in AWS: keep what AWS shows, so the difference is updated.
	assert.Equal(t, observedA, keepIAMInstanceProfileSpec(profile("", "profile-b"), observedA))
	assert.Nil(t, keepIAMInstanceProfileSpec(profile("", "profile-a"), nil))

	// No profile in the spec: not managed, so a profile attached outside the
	// controller shows no difference and is never removed.
	assert.Nil(t, keepIAMInstanceProfileSpec(nil, observedA))
	assert.Equal(t, profile("", ""), keepIAMInstanceProfileSpec(profile("", ""), observedA))
}

// stubEC2Actions returns a resource manager whose EC2 client posts to a stub
// that answers each action with its response, and records every call's form.
func stubEC2Actions(t *testing.T, responses map[string]string) (*resourceManager, *[]url.Values) {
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

func associations(items ...string) string {
	out := `<DescribeIamInstanceProfileAssociationsResponse><requestId>r</requestId><iamInstanceProfileAssociationSet>`
	for _, i := range items {
		out += i
	}
	return out + `</iamInstanceProfileAssociationSet></DescribeIamInstanceProfileAssociationsResponse>`
}

func association(id, arn, state string) string {
	return fmt.Sprintf(`<item><associationId>%s</associationId><instanceId>i-0123</instanceId><iamInstanceProfile><arn>%s</arn><id>AIPA</id></iamInstanceProfile><state>%s</state></item>`, id, arn, state)
}

var profileChangeResponses = map[string]string{
	"AssociateIamInstanceProfile":          `<AssociateIamInstanceProfileResponse><requestId>r</requestId></AssociateIamInstanceProfileResponse>`,
	"ReplaceIamInstanceProfileAssociation": `<ReplaceIamInstanceProfileAssociationResponse><requestId>r</requestId></ReplaceIamInstanceProfileAssociationResponse>`,
}

func instanceWithProfile(p *svcapitypes.IAMInstanceProfileSpecification) *resource {
	return &resource{&svcapitypes.Instance{
		Spec:   svcapitypes.InstanceSpec{IAMInstanceProfile: p},
		Status: svcapitypes.InstanceStatus{InstanceID: aws.String("i-0123")},
	}}
}

func TestSyncIAMInstanceProfile(t *testing.T) {
	tests := []struct {
		name         string
		desired      *svcapitypes.IAMInstanceProfileSpecification
		associations string
		wantCall     url.Values // the change call made after the describe, if any
		wantRequeue  bool
	}{
		{
			name:         "replace an associated profile",
			desired:      profile("", "profile-b"),
			associations: associations(association("iip-assoc-1", profileAARN, "associated")),
			wantCall:     url.Values{"Action": {"ReplaceIamInstanceProfileAssociation"}, "AssociationId": {"iip-assoc-1"}, "IamInstanceProfile.Name": {"profile-b"}},
			wantRequeue:  true,
		},
		{
			name:         "associate when none is associated",
			desired:      profile(profileBARN, ""),
			associations: associations(),
			wantCall:     url.Values{"Action": {"AssociateIamInstanceProfile"}, "InstanceId": {"i-0123"}, "IamInstanceProfile.Arn": {profileBARN}},
			wantRequeue:  true,
		},
		{
			name:         "associate when the old association is already disassociated",
			desired:      profile("", "profile-b"),
			associations: associations(association("iip-assoc-0", profileAARN, "disassociated")),
			wantCall:     url.Values{"Action": {"AssociateIamInstanceProfile"}, "InstanceId": {"i-0123"}, "IamInstanceProfile.Name": {"profile-b"}},
			wantRequeue:  true,
		},
		{
			name:         "wait while the desired profile is being associated",
			desired:      profile("", "profile-b"),
			associations: associations(association("iip-assoc-2", profileBARN, "associating")),
			wantRequeue:  true,
		},
		{
			name:         "replace a profile that is still being associated with another one",
			desired:      profile(profileAARN, ""),
			associations: associations(association("iip-assoc-2", profileBARN, "associating")),
			wantCall:     url.Values{"Action": {"ReplaceIamInstanceProfileAssociation"}, "AssociationId": {"iip-assoc-2"}, "IamInstanceProfile.Arn": {profileAARN}},
			wantRequeue:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string]string{"DescribeIamInstanceProfileAssociations": tt.associations}
			for k, v := range profileChangeResponses {
				responses[k] = v
			}
			rm, calls := stubEC2Actions(t, responses)

			err := rm.syncIAMInstanceProfile(context.Background(), instanceWithProfile(tt.desired), instanceWithProfile(profile(profileAARN, "")))

			var requeue *ackrequeue.RequeueNeededAfter
			if tt.wantRequeue {
				require.True(t, errors.As(err, &requeue), "want a requeue, got %v", err)
			} else {
				require.NoError(t, err)
			}

			require.NotEmpty(t, *calls)
			describe := (*calls)[0]
			assert.Equal(t, "DescribeIamInstanceProfileAssociations", describe.Get("Action"))
			assert.Equal(t, "instance-id", describe.Get("Filter.1.Name"))
			assert.Equal(t, "i-0123", describe.Get("Filter.1.Value.1"))

			if tt.wantCall == nil {
				assert.Len(t, *calls, 1, "no change call expected")
				return
			}
			require.Len(t, *calls, 2)
			got := (*calls)[1]
			for k := range tt.wantCall {
				assert.Equal(t, tt.wantCall.Get(k), got.Get(k), k)
			}
			for k := range got {
				if k == "Version" {
					continue
				}
				_, expected := tt.wantCall[k]
				assert.True(t, expected, "unexpected parameter %s=%s", k, got.Get(k))
			}
		})
	}
}

func TestSyncIAMInstanceProfile_NotManaged(t *testing.T) {
	// A spec without a profile, or with an empty one, makes no call, so a
	// profile attached outside the controller is never removed.
	for _, desired := range []*svcapitypes.IAMInstanceProfileSpecification{nil, profile("", "")} {
		rm, calls := stubEC2Actions(t, map[string]string{})
		err := rm.syncIAMInstanceProfile(context.Background(), instanceWithProfile(desired), instanceWithProfile(profile(profileAARN, "")))
		require.NoError(t, err)
		assert.Empty(t, *calls)
	}
}

func TestSyncIAMInstanceProfile_ConflictingSpec(t *testing.T) {
	rm, calls := stubEC2Actions(t, map[string]string{})
	err := rm.syncIAMInstanceProfile(context.Background(), instanceWithProfile(profile(profileAARN, "profile-b")), instanceWithProfile(profile(profileAARN, "")))
	var terminal *ackerr.TerminalError
	require.True(t, errors.As(err, &terminal), "want a terminal error, got %v", err)
	assert.Empty(t, *calls)
}

func TestSyncIAMInstanceProfile_APIError(t *testing.T) {
	rm, _ := stubEC2Actions(t, map[string]string{
		"DescribeIamInstanceProfileAssociations": associations(association("iip-assoc-1", profileAARN, "associated")),
	}) // ReplaceIamInstanceProfileAssociation is answered with an error
	err := rm.syncIAMInstanceProfile(context.Background(), instanceWithProfile(profile("", "profile-b")), instanceWithProfile(profile(profileAARN, "")))
	require.Error(t, err)
	var requeue *ackrequeue.RequeueNeededAfter
	assert.False(t, errors.As(err, &requeue), "an API error must be returned, not a requeue")
}

func TestCustomUpdateInstance_ChangesIAMInstanceProfile(t *testing.T) {
	responses := map[string]string{
		"DescribeIamInstanceProfileAssociations": associations(association("iip-assoc-1", profileAARN, "associated")),
	}
	for k, v := range profileChangeResponses {
		responses[k] = v
	}
	rm, calls := stubEC2Actions(t, responses)

	desired := instanceWithProfile(profile("", "profile-b"))
	latest := instanceWithProfile(profile(profileAARN, ""))
	latest.ko.Status.State = &svcapitypes.InstanceState{Name: aws.String("running")}
	delta := ackcompare.NewDelta()
	delta.Add("Spec.IAMInstanceProfile.ARN", nil, latest.ko.Spec.IAMInstanceProfile.ARN)
	delta.Add("Spec.IAMInstanceProfile.Name", desired.ko.Spec.IAMInstanceProfile.Name, nil)

	_, err := rm.customUpdateInstance(context.Background(), desired, latest, delta)

	var requeue *ackrequeue.RequeueNeededAfter
	require.True(t, errors.As(err, &requeue), "want a requeue until the read shows the new profile, got %v", err)
	require.Len(t, *calls, 2)
	assert.Equal(t, "ReplaceIamInstanceProfileAssociation", (*calls)[1].Get("Action"))
	assert.Equal(t, "profile-b", (*calls)[1].Get("IamInstanceProfile.Name"))
}
