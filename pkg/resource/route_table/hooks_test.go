package route_table

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestCustomerPreCompare(t *testing.T) {
	type Routes []*svcapitypes.CreateRouteInput

	peeringRoute := func(pcxID string, cidr string) *svcapitypes.CreateRouteInput {
		return &svcapitypes.CreateRouteInput{
			DestinationCIDRBlock:   aws.String(cidr),
			VPCPeeringConnectionID: aws.String(pcxID),
		}
	}

	createRouteTableTestResource := func(routes []*svcapitypes.CreateRouteInput) *resource {
		return &resource{
			ko: &svcapitypes.RouteTable{
				Spec: svcapitypes.RouteTableSpec{
					Routes: routes,
				},
			},
		}
	}

	assertRoutesIdentical := func(t *testing.T, a, b []*svcapitypes.CreateRouteInput) {
		assert.Len(t, a, len(b))
		for i := range a {
			assert.EqualValues(t, a[i], b[i])
		}
	}

	tt := []struct {
		id            string
		desiredRoutes Routes
		latestRoutes  Routes
		toAdd         Routes
		toDelete      Routes
	}{
		{"all identical",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			nil, nil,
		},
		{"add route",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			nil,
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			nil,
		},
		{"delete route",
			nil,
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			nil,
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
		},
		{"keep one delete one",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.1.0/24"), peeringRoute("pcx-123", "172.30.2.0/24")},
			nil,
			Routes{peeringRoute("pcx-123", "172.30.2.0/24")},
		},
		{"keep one add one",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24"), peeringRoute("pcx-123", "172.30.2.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.1.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.2.0/24")},
			nil,
		},
		{"keep one add one delete one",
			Routes{peeringRoute("pcx-123", "172.30.1.0/24"), peeringRoute("pcx-123", "172.30.2.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.1.0/24"), peeringRoute("pcx-123", "172.30.3.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.2.0/24")},
			Routes{peeringRoute("pcx-123", "172.30.3.0/24")},
		},
	}

	for _, tti := range tt {
		t.Run(tti.id, func(t *testing.T) {
			delta := ackcompare.NewDelta()
			a := createRouteTableTestResource(tti.desiredRoutes)
			b := createRouteTableTestResource(tti.latestRoutes)
			customPreCompare(delta, a, b)
			if len(tti.toAdd) == 0 && len(tti.toDelete) == 0 {
				assert.Equal(t, 0, len(delta.Differences))
			} else {
				diff := delta.Differences[0]
				diffA := diff.A.([]*svcapitypes.CreateRouteInput)
				diffB := diff.B.([]*svcapitypes.CreateRouteInput)
				assert.True(t, diff.Path.Contains("Spec.Routes"))
				assert.ElementsMatch(t, tti.desiredRoutes, diffA)
				assert.ElementsMatch(t, tti.latestRoutes, diffB)

				// Check the different routes are identified correctly
				toAdd, toDelete := getRoutesDifference(tti.desiredRoutes, tti.latestRoutes)
				assertRoutesIdentical(t, tti.toAdd, toAdd)
				assertRoutesIdentical(t, tti.toDelete, toDelete)
			}
		})
	}
}

const (
	localRouteXML = `<item><destinationCidrBlock>10.0.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId><state>active</state><origin>CreateRouteTable</origin></item>`
	igwRouteXML   = `<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><gatewayId>igw-1</gatewayId><state>active</state><origin>CreateRoute</origin></item>`
)

// stubEC2 returns a resource manager whose EC2 client talks to a stub that
// accepts every change, and whose DescribeRouteTables returns routes.
func stubEC2(t *testing.T, routes string) *resourceManager {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		table := `<routeTableId>rtb-1</routeTableId><vpcId>vpc-1</vpcId><routeSet>`
		switch action := form.Get("Action"); action {
		case "CreateRouteTable":
			_, _ = io.WriteString(w, `<CreateRouteTableResponse><routeTable>`+table+localRouteXML+`</routeSet></routeTable></CreateRouteTableResponse>`)
		case "DescribeRouteTables":
			_, _ = io.WriteString(w, `<DescribeRouteTablesResponse><routeTableSet><item>`+table+routes+`</routeSet></item></routeTableSet></DescribeRouteTablesResponse>`)
		default:
			_, _ = io.WriteString(w, `<`+action+`Response></`+action+`Response>`)
		}
	}))
	t.Cleanup(srv.Close)
	return &resourceManager{
		sdkapi:  svcsdk.New(svcsdk.Options{Region: "us-west-2", BaseEndpoint: aws.String(srv.URL), Credentials: aws.AnonymousCredentials{}}),
		metrics: ackmetrics.NewMetrics("ec2"),
	}
}

func routeTable(routes ...*svcapitypes.CreateRouteInput) *resource {
	return &resource{ko: &svcapitypes.RouteTable{
		Spec:   svcapitypes.RouteTableSpec{VPCID: aws.String("vpc-1"), Routes: routes},
		Status: svcapitypes.RouteTableStatus{RouteTableID: aws.String("rtb-1")},
	}}
}

func igwRoute() *svcapitypes.CreateRouteInput {
	return &svcapitypes.CreateRouteInput{
		DestinationCIDRBlock: aws.String("0.0.0.0/0"),
		GatewayID:            aws.String("igw-1"),
	}
}

// assertWaitsForRoutes checks that r is marked as not synced if waits is true,
// and otherwise has no ACK.ResourceSynced condition, so the runtime sets it.
func assertWaitsForRoutes(t *testing.T, r *resource, waits bool) {
	t.Helper()
	synced := ackcondition.Synced(r)
	if !waits {
		assert.Nil(t, synced)
		return
	}
	require.NotNil(t, synced)
	assert.Equal(t, corev1.ConditionFalse, synced.Status)
	assert.Equal(t, routesNotInStatusMessage, *synced.Message)
}

// After a create, the runtime reads the route table with what sdkCreate
// returned, and takes the status from that read.
func TestCreate_WaitsForRoutes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		routes string
		waits  bool
	}{
		{"the read has the route", localRouteXML + igwRouteXML, false},
		{"the read does not have the route yet", localRouteXML, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rm := stubEC2(t, tc.routes)
			desired := routeTable(igwRoute())
			desired.ko.Status = svcapitypes.RouteTableStatus{}
			created, err := rm.sdkCreate(context.Background(), desired)
			require.NoError(t, err)
			observed, err := rm.sdkFind(context.Background(), created)
			require.NoError(t, err)
			assertWaitsForRoutes(t, observed, tc.waits)
		})
	}
	t.Run("no routes", func(t *testing.T) {
		created, err := stubEC2(t, localRouteXML).sdkCreate(context.Background(), routeTable())
		require.NoError(t, err)
		assertWaitsForRoutes(t, created, false)
	})
}

func TestUpdate_WaitsForRoutes(t *testing.T) {
	for _, tc := range []struct {
		name            string
		desired, latest *resource
		routes          string
		waits           bool
	}{
		{"added", routeTable(igwRoute()), routeTable(), localRouteXML + igwRouteXML, false},
		{"added, not in the read yet", routeTable(igwRoute()), routeTable(), localRouteXML, true},
		{"deleted", routeTable(), routeTable(igwRoute()), localRouteXML, false},
		{"deleted, still in the read", routeTable(), routeTable(igwRoute()), localRouteXML + igwRouteXML, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delta := ackcompare.NewDelta()
			customPreCompare(delta, tc.desired, tc.latest)
			require.True(t, delta.DifferentAt("Spec.Routes"))
			updated, err := stubEC2(t, tc.routes).customUpdateRouteTable(
				context.Background(), tc.desired, tc.latest, delta,
			)
			require.NoError(t, err)
			assertWaitsForRoutes(t, updated, tc.waits)
			assert.Nil(t, ackcondition.Synced(tc.desired), "desired must not be changed")
		})
	}
}

// A route that is missing for another reason than a change just made, such as
// drift, does not set the condition.
func TestFind_DoesNotWaitWithoutAChange(t *testing.T) {
	observed, err := stubEC2(t, localRouteXML).sdkFind(context.Background(), routeTable(igwRoute()))
	require.NoError(t, err)
	assertWaitsForRoutes(t, observed, false)
}

func TestRoutesMatchStatus(t *testing.T) {
	type (
		spec   = svcapitypes.CreateRouteInput
		status = svcapitypes.Route
	)
	created := aws.String("CreateRoute")
	cidr := aws.String("10.1.0.0/16")
	for _, tc := range []struct {
		name     string
		routes   []*spec
		statuses []*status
		want     bool
	}{
		{"nothing", nil, nil, true},
		{"only the local route", nil, []*status{{DestinationCIDRBlock: cidr, GatewayID: aws.String("local"), Origin: aws.String("CreateRouteTable")}}, true},
		{"missing", []*spec{{DestinationCIDRBlock: cidr, GatewayID: aws.String("igw-1")}}, nil, false},
		{"old target", []*spec{{DestinationCIDRBlock: cidr, NATGatewayID: aws.String("nat-1")}}, []*status{{DestinationCIDRBlock: cidr, GatewayID: aws.String("igw-1"), Origin: created}}, false},
		{"not canonical CIDR block", []*spec{{DestinationCIDRBlock: aws.String("10.1.2.3/16"), GatewayID: aws.String("igw-1")}}, []*status{{DestinationCIDRBlock: cidr, GatewayID: aws.String("igw-1"), Origin: created}}, true},
		{"not canonical IPv6 CIDR block", []*spec{{DestinationIPv6CIDRBlock: aws.String("2001:DB8:0::/48"), EgressOnlyInternetGatewayID: aws.String("eigw-1")}}, []*status{{DestinationIPv6CIDRBlock: aws.String("2001:db8::/48"), EgressOnlyInternetGatewayID: aws.String("eigw-1"), Origin: created}}, true},
		{"VPC endpoint", []*spec{{DestinationCIDRBlock: cidr, VPCEndpointID: aws.String("vpce-1")}}, []*status{{DestinationCIDRBlock: cidr, GatewayID: aws.String("vpce-1"), Origin: created}}, true},
		{"instance", []*spec{{DestinationCIDRBlock: cidr, InstanceID: aws.String("i-1")}}, []*status{{DestinationCIDRBlock: cidr, InstanceID: aws.String("i-1"), NetworkInterfaceID: aws.String("eni-1"), Origin: created}}, true},
		{"prefix lists", []*spec{{DestinationPrefixListID: aws.String("pl-1"), GatewayID: aws.String("igw-1")}}, []*status{{DestinationPrefixListID: aws.String("pl-2"), GatewayID: aws.String("vpce-1"), Origin: created}}, true},
		{"propagated route", nil, []*status{{DestinationCIDRBlock: cidr, GatewayID: aws.String("vgw-1"), Origin: aws.String("EnableVgwRoutePropagation")}}, true},
		{"deleted route", nil, []*status{{DestinationCIDRBlock: cidr, GatewayID: aws.String("igw-1"), Origin: created}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, routesMatchStatus(tc.routes, tc.statuses))
		})
	}
}
