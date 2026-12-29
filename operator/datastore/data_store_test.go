package datastore

import (
	"testing"

	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	registrystorage "github.com/ssvlabs/ssv/registry/storage"
)

func TestNewOperatorDataStore(t *testing.T) {
	t.Run("initializes with nil data", func(t *testing.T) {
		store := New(nil).(*operatorDataStore)

		assert.NotNil(t, store)
		assert.Nil(t, store.operatorData)
		assert.False(t, store.operatorIDReady)
	})

	t.Run("initializes with valid data", func(t *testing.T) {
		data := &registrystorage.OperatorData{ID: 1}
		store := New(data).(*operatorDataStore)

		assert.NotNil(t, store)
		require.NotNil(t, store.operatorData)
		assert.Equal(t, spectypes.OperatorID(1), store.operatorData.ID)
		assert.True(t, store.operatorIDReady)
	})
}

func TestSetAndGetOperatorData(t *testing.T) {
	store := New(nil).(*operatorDataStore)

	data := &registrystorage.OperatorData{ID: 123}
	store.SetOperatorData(data)

	returnedData := store.GetOperatorData()
	assert.Equal(t, data, returnedData)
}

func TestSetOperatorDataConditions(t *testing.T) {
	t.Run("valid data sets operator ID ready", func(t *testing.T) {
		store := New(nil).(*operatorDataStore)
		data := &registrystorage.OperatorData{ID: 123}

		store.SetOperatorData(data)

		assert.True(t, store.OperatorIDReady(), "Operator ID should be marked as ready")
		assert.Equal(t, spectypes.OperatorID(123), store.operatorData.ID, "Operator ID should match the input data")
	})

	t.Run("nil data does not set operator ID ready", func(t *testing.T) {
		store := New(nil).(*operatorDataStore)

		store.SetOperatorData(nil)

		assert.False(t, store.OperatorIDReady(), "Operator ID should not be marked as ready with nil data")
		assert.Nil(t, store.operatorData, "Operator data should remain nil")
	})

	t.Run("data with zero ID does not set operator ID ready", func(t *testing.T) {
		store := New(nil).(*operatorDataStore)
		data := &registrystorage.OperatorData{ID: 0}

		store.SetOperatorData(data)

		assert.False(t, store.OperatorIDReady(), "Operator ID should not be marked as ready with zero ID")
		assert.Equal(t, spectypes.OperatorID(0), store.operatorData.ID, "Operator ID should be zero")
	})
}

func TestGetOperatorID(t *testing.T) {
	data := &registrystorage.OperatorData{ID: 123}
	store := New(data).(*operatorDataStore)

	operatorID := store.GetOperatorID()
	assert.Equal(t, spectypes.OperatorID(123), operatorID)
}

func TestOperatorIDReady(t *testing.T) {
	store := New(nil).(*operatorDataStore)
	assert.False(t, store.OperatorIDReady())

	data := &registrystorage.OperatorData{ID: 123}
	store.SetOperatorData(data)
	assert.True(t, store.OperatorIDReady())
}

// The operator's ID is reported once it's known: here with its OperatorAdded event, on later starts right away.
func TestOperatorInfoMetric(t *testing.T) {
	const newID, knownID = 4242, 4243

	before := reportedOperators(t)
	store := New(nil)
	require.Equal(t, before, reportedOperators(t))

	store.SetOperatorData(&registrystorage.OperatorData{ID: newID})
	require.Equal(t, int64(1), reportedOperators(t)[newID])

	New(&registrystorage.OperatorData{ID: knownID})
	require.Equal(t, int64(1), reportedOperators(t)[knownID])
}

// reportedOperators returns the values of the operator info metric by operator ID.
func reportedOperators(t *testing.T) map[int64]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, pkgTestMetricReader.Collect(t.Context(), &rm))
	operators := make(map[int64]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			require.Equal(t, "ssv.operator.info", m.Name)
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "%s is not an int64 gauge", m.Name)
			for _, dp := range gauge.DataPoints {
				id, ok := dp.Attributes.Value("ssv.operator.id")
				require.True(t, ok)
				operators[id.AsInt64()] = dp.Value
			}
		}
	}
	return operators
}
