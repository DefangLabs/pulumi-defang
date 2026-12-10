package aws

import (
	"testing"

	"github.com/DefangLabs/pulumi-defang/provider/compose"
	awsxec2 "github.com/pulumi/pulumi-awsx/sdk/v3/go/awsx/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveNatGatewayStrategy(t *testing.T) {
	publicSvc := compose.ServiceConfig{Ports: []compose.ServicePortConfig{{Target: 80, Mode: compose.PortModeHost}}}
	privateSvc := compose.ServiceConfig{} // no host ports: private, default network allows egress
	managedSvc := compose.ServiceConfig{Postgres: &compose.PostgresConfig{}}

	objectStoreSvc := compose.ServiceConfig{ObjectStore: &compose.ObjectStoreConfig{}}
	sidecarSvc := compose.ServiceConfig{NetworkMode: "service:a"}

	tests := []struct {
		name     string
		value    string
		services compose.Services
		want     awsxec2.NatGatewayStrategy
		wantErr  bool
	}{
		{"auto, no services", "Auto", nil, awsxec2.NatGatewayStrategyNone, false},
		{"auto, public only", "Auto", compose.Services{"a": publicSvc}, awsxec2.NatGatewayStrategyNone, false},
		{"auto, managed only", "Auto", compose.Services{"a": managedSvc}, awsxec2.NatGatewayStrategyNone, false},
		{"auto, object store only", "Auto", compose.Services{"a": objectStoreSvc}, awsxec2.NatGatewayStrategyNone, false},
		{
			"auto, public with sidecar", "Auto",
			compose.Services{"a": publicSvc, "s": sidecarSvc}, awsxec2.NatGatewayStrategyNone, false,
		},
		{
			"auto, private needs egress", "Auto",
			compose.Services{"a": publicSvc, "b": privateSvc}, awsxec2.NatGatewayStrategySingle, false,
		},
		{"explicit none wins", "None", compose.Services{"b": privateSvc}, awsxec2.NatGatewayStrategyNone, false},
		{"explicit single", "Single", nil, awsxec2.NatGatewayStrategySingle, false},
		{"explicit one per az", "OnePerAz", nil, awsxec2.NatGatewayStrategyOnePerAz, false},
		{"invalid", "Bogus", nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveNatGatewayStrategy(tt.value, nil, tt.services)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
