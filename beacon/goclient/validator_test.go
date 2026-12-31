package goclient

import (
	"net/http"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The registrations collector submits a batch every slot, mostly an empty one: that sends and logs
// nothing, while a non-empty batch is sent and logged once.
func TestSubmitValidatorRegistrations(t *testing.T) {
	registration := &api.VersionedSignedValidatorRegistration{
		Version: spec.BuilderVersionV1,
		V1: &eth2apiv1.SignedValidatorRegistration{
			Message: &eth2apiv1.ValidatorRegistration{GasLimit: 30_000_000, Timestamp: time.Unix(1_700_000_000, 0)},
		},
	}
	for name, tc := range map[string]struct {
		registrations []*api.VersionedSignedValidatorRegistration
		want          int // requests to the beacon node, and submission logs
	}{
		"empty": {registrations: nil, want: 0},
		"one":   {registrations: []*api.VersionedSignedValidatorRegistration{registration}, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			node := newStatusNode(t, "/eth/v1/validator/register_validator", http.StatusOK)
			core, logs := observer.New(zapcore.InfoLevel)
			client, err := New(t.Context(), zap.New(core), Options{
				BeaconNodeAddr: node.srv.URL,
				CommonTimeout:  time.Second,
				LongTimeout:    time.Second,
			})
			require.NoError(t, err)

			require.NoError(t, client.SubmitValidatorRegistrations(t.Context(), tc.registrations))
			require.Equal(t, tc.want, node.requestCount())
			require.Equal(t, tc.want, logs.FilterMessage("submitted validator registrations").Len())
		})
	}
}
