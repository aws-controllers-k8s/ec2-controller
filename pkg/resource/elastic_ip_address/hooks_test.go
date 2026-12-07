package elastic_ip_address

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"

	svcapitypes "github.com/aws-controllers-k8s/ec2-controller/apis/v1alpha1"
)

func TestMoveIPAMPoolIDFromPublicIPv4Pool(t *testing.T) {
	tests := []struct {
		name               string
		publicIPv4Pool     *string
		ipamPoolID         *string
		wantPublicIPv4Pool *string
		wantIPAMPoolID     *string
	}{
		{
			name:           "adopted address from an IPAM pool",
			publicIPv4Pool: aws.String("ipam-pool-0abc"),
			wantIPAMPoolID: aws.String("ipam-pool-0abc"),
		},
		{
			name:           "created address from an IPAM pool",
			publicIPv4Pool: aws.String("ipam-pool-0abc"),
			ipamPoolID:     aws.String("ipam-pool-0abc"),
			wantIPAMPoolID: aws.String("ipam-pool-0abc"),
		},
		{
			name:               "amazon pool",
			publicIPv4Pool:     aws.String("amazon"),
			wantPublicIPv4Pool: aws.String("amazon"),
		},
		{
			name:               "BYOIP pool",
			publicIPv4Pool:     aws.String("ipv4pool-ec2-0123"),
			wantPublicIPv4Pool: aws.String("ipv4pool-ec2-0123"),
		},
		{
			name:           "no pool reported",
			ipamPoolID:     aws.String("ipam-pool-0abc"),
			wantIPAMPoolID: aws.String("ipam-pool-0abc"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ko := &svcapitypes.ElasticIPAddress{
				Spec: svcapitypes.ElasticIPAddressSpec{
					PublicIPv4Pool: tt.publicIPv4Pool,
					IPAMPoolID:     tt.ipamPoolID,
				},
			}
			moveIPAMPoolIDFromPublicIPv4Pool(ko)
			assert.Equal(t, tt.wantPublicIPv4Pool, ko.Spec.PublicIPv4Pool)
			assert.Equal(t, tt.wantIPAMPoolID, ko.Spec.IPAMPoolID)
		})
	}
}
