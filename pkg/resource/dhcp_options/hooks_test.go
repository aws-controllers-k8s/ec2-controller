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

package dhcp_options

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
	"github.com/aws-controllers-k8s/ec2-controller/pkg/tags"
)

// stubResponses are the EC2 replies the stub returns, by Action. The
// DescribeDhcpOptions reply carries the tags AWS holds before the tag sync.
var stubResponses = map[string]string{
	"AssociateDhcpOptions": `<AssociateDhcpOptionsResponse><return>true</return></AssociateDhcpOptionsResponse>`,
	"DescribeDhcpOptions":  `<DescribeDhcpOptionsResponse><dhcpOptionsSet><item><dhcpOptionsId>dopt-0123</dhcpOptionsId><tagSet><item><key>initialtagkey</key><value>initialtagvalue</value></item></tagSet></item></dhcpOptionsSet></DescribeDhcpOptionsResponse>`,
	"DescribeVpcs":         `<DescribeVpcsResponse><vpcSet><item><vpcId>vpc-1</vpcId></item></vpcSet></DescribeVpcsResponse>`,
	"CreateTags":           `<CreateTagsResponse><return>true</return></CreateTagsResponse>`,
	"DeleteTags":           `<DeleteTagsResponse><return>true</return></DeleteTagsResponse>`,
}

// stubEC2 returns a resource manager whose EC2 client posts to a stub that
// answers each Action from stubResponses, and the Actions it received. An
// unknown Action gets an HTTP 400 so a missing stub fails the test.
func stubEC2(t *testing.T) (*resourceManager, func() []string) {
	var mu sync.Mutex
	actions := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		action := form.Get("Action")
		mu.Lock()
		actions = append(actions, action)
		mu.Unlock()
		resp, ok := stubResponses[action]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `<Response><Errors><Error><Code>UnexpectedAction</Code><Message>`+action+`</Message></Error></Errors></Response>`)
			return
		}
		_, _ = io.WriteString(w, resp)
	}))
	t.Cleanup(srv.Close)
	return &resourceManager{
		sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
		metrics: ackmetrics.NewMetrics("ec2"),
	}, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, actions...)
	}
}

func dhcpOptions(tagKey, tagValue string, vpcs ...string) *resource {
	ko := &svcapitypes.DHCPOptions{}
	ko.Status.DHCPOptionsID = aws.String("dopt-0123")
	ko.Spec.Tags = []*svcapitypes.Tag{{Key: aws.String(tagKey), Value: aws.String(tagValue)}}
	if len(vpcs) > 0 {
		ko.Spec.VPC = aws.StringSlice(vpcs)
	}
	return &resource{ko}
}

// Changing the VPC and the tags in one update must return the desired tags,
// not the tags AWS held before the tag sync.
func TestCustomUpdateDHCPOptions_VPCAndTagsChangeKeepsDesiredTags(t *testing.T) {
	rm, actions := stubEC2(t)
	latest := dhcpOptions("initialtagkey", "initialtagvalue")
	desired := dhcpOptions("updatedtagkey", "updatedtagvalue", "vpc-1")
	delta := newResourceDelta(desired, latest)
	require.True(t, delta.DifferentAt("Spec.VPC"))
	require.True(t, delta.DifferentAt("Spec.Tags"))

	updated, err := rm.customUpdateDHCPOptions(context.Background(), desired, latest, delta)
	require.NoError(t, err)

	assert.Contains(t, actions(), "AssociateDhcpOptions")
	assert.Contains(t, actions(), "DeleteTags")
	assert.Contains(t, actions(), "CreateTags")
	assert.True(t, tags.Equal(desired.ko.Spec.Tags, updated.ko.Spec.Tags),
		"returned tags %v, want %v", tagKeys(updated.ko.Spec.Tags), tagKeys(desired.ko.Spec.Tags))
	assert.Equal(t, aws.StringSlice([]string{"vpc-1"}), updated.ko.Spec.VPC)
}

// A tags-only change returns the desired tags and does not read the resource.
func TestCustomUpdateDHCPOptions_TagsOnlyChangeKeepsDesiredTags(t *testing.T) {
	rm, actions := stubEC2(t)
	latest := dhcpOptions("initialtagkey", "initialtagvalue", "vpc-1")
	desired := dhcpOptions("updatedtagkey", "updatedtagvalue", "vpc-1")
	delta := newResourceDelta(desired, latest)
	require.False(t, delta.DifferentAt("Spec.VPC"))
	require.True(t, delta.DifferentAt("Spec.Tags"))

	updated, err := rm.customUpdateDHCPOptions(context.Background(), desired, latest, delta)
	require.NoError(t, err)

	assert.NotContains(t, actions(), "DescribeDhcpOptions")
	assert.NotContains(t, actions(), "AssociateDhcpOptions")
	assert.True(t, tags.Equal(desired.ko.Spec.Tags, updated.ko.Spec.Tags))
	assert.Equal(t, aws.StringSlice([]string{"vpc-1"}), updated.ko.Spec.VPC)
}

func tagKeys(ts []*svcapitypes.Tag) []string {
	keys := []string{}
	for _, t := range ts {
		if t != nil && t.Key != nil {
			keys = append(keys, *t.Key)
		}
	}
	return keys
}
