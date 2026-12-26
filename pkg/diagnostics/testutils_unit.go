//go:build unit

package diagnostics

import (
	"fmt"
	"reflect"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opencensus.io/stats/view"
	"go.opencensus.io/tag"
)

// NewTag is a helper to create an opencensus tag that can be used in the different helpers here
func NewTag(key string, value string) tag.Tag {
	return tag.Tag{
		Key:   tag.MustNewKey(key),
		Value: value,
	}
}

// GetCountValueForObservationWithTagSet is a helper to find a row out of a slice of rows retrieved when executing meter.RetrieveData
// This particular row should have the tags present in the tag set.
func GetCountValueForObservationWithTagSet(rows []*view.Row, wantedTagSetCount map[tag.Tag]bool) int64 {
	for _, row := range rows {
		foundTags := 0
		for _, aTag := range row.Tags {
			if wantedTagSetCount[aTag] {
				foundTags++
			}
		}
		if foundTags == len(wantedTagSetCount) {
			return row.Data.(*view.CountData).Value
		}
	}
	return 0
}

// GetLastValueForObservationWithTagset is a helper to find a row out of a slice of rows retrieved when executing meter.RetrieveData
// This particular row should have the tags present in the tag set.
func GetLastValueForObservationWithTagset(rows []*view.Row, wantedTagSetCount map[tag.Tag]bool) (bool, float64) {
	for _, row := range rows {
		foundTags := 0
		for _, aTag := range row.Tags {
			if wantedTagSetCount[aTag] {
				foundTags++
			}
		}
		if foundTags == len(wantedTagSetCount) {
			return true, row.Data.(*view.LastValueData).Value
		}
	}
	return false, -1
}

// RequireTagExist tries to find a tag in a slice of rows return from meter.RetrieveData
func RequireTagExist(t *testing.T, rows []*view.Row, wantedTag tag.Tag) {
	t.Helper()
	var found bool
outerLoop:
	for _, row := range rows {
		for _, aTag := range row.Tags {
			if reflect.DeepEqual(wantedTag, aTag) {
				found = true
				break outerLoop
			}
		}
	}
	require.True(t, found, fmt.Sprintf("did not find tag (%s) in rows:", wantedTag), rows)
}

// RequireTagNotExist checks a tag in a slice of rows return from meter.RetrieveData is not present
func RequireTagNotExist(t *testing.T, rows []*view.Row, wantedTag tag.Tag) {
	t.Helper()
	var found bool
outerLoop:
	for _, row := range rows {
		for _, aTag := range row.Tags {
			if reflect.DeepEqual(wantedTag, aTag) {
				found = true
				break outerLoop
			}
		}
	}
	require.False(t, found, fmt.Sprintf("found tag (%s) in rows:", wantedTag), rows)
}

// NewComponentMetricsTestMeter installs isolated component metrics for a non-parallel API test.
func NewComponentMetricsTestMeter(t *testing.T) view.Meter {
	t.Helper()
	previous := DefaultComponentMonitoring
	DefaultComponentMonitoring = newComponentMetrics()
	meter := view.NewMeter()
	meter.Start()
	t.Cleanup(func() {
		DefaultComponentMonitoring = previous
		meter.Stop()
	})
	require.NoError(t, DefaultComponentMonitoring.Init(meter, "test", "default", view.Distribution(1, 10)))
	return meter
}

// RequireBulkPubsubEgressMetrics checks a single bulk request's count, latency, and confirmed event count.
func RequireBulkPubsubEgressMetrics(t *testing.T, meter view.Meter, component, topic string, success bool, eventCount float64) {
	t.Helper()
	batches, err := meter.RetrieveData("component/pubsub_egress/bulk/count")
	require.NoError(t, err)
	require.Len(t, batches, 1)
	require.Equal(t, int64(1), batches[0].Data.(*view.CountData).Value)
	RequireTagExist(t, batches, NewTag("component", component))
	RequireTagExist(t, batches, NewTag("topic", topic))
	RequireTagExist(t, batches, NewTag("success", strconv.FormatBool(success)))

	latencies, err := meter.RetrieveData("component/pubsub_egress/bulk/latencies")
	require.NoError(t, err)
	require.Len(t, latencies, 1)
	require.Equal(t, int64(1), latencies[0].Data.(*view.DistributionData).Count)
	RequireTagExist(t, latencies, NewTag("success", strconv.FormatBool(success)))

	single, err := meter.RetrieveData("component/pubsub_egress/count")
	require.NoError(t, err)
	require.Empty(t, single)

	events, err := meter.RetrieveData("component/pubsub_egress/bulk/event_count")
	require.NoError(t, err)
	if eventCount == 0 {
		require.Empty(t, events)
		return
	}
	require.Len(t, events, 1)
	require.InDelta(t, eventCount, events[0].Data.(*view.SumData).Value, 0)
	RequireTagExist(t, events, NewTag("component", component))
	RequireTagExist(t, events, NewTag("topic", topic))
	RequireTagExist(t, events, NewTag("success", "true"))
}
