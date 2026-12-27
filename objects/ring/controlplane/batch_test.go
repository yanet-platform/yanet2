package ring_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
)

// Test_RingService_ReadRecords_BatchOwnership verifies that a later send
// leaves the first batch intact and a send failure ends the stream.
func Test_RingService_ReadRecords_BatchOwnership(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)
	fixture.capture.Link("captures", 16)

	ctx, cancel := context.WithTimeout(t.Context(), recordsTimeout)
	defer cancel()
	stream := newHeldStream(ctx)
	ended := make(chan error, 1)
	go func() {
		ended <- fixture.service.ReadRecords(fbtest.Receive(ringfb.NewReadRecordsRequest("captures")), stream)
	}()

	// Each round publishes both frames together. Hold the first send until
	// the next round has published, so the two reads cannot coalesce.
	stream.requireOpened(t)
	frames := make([][]byte, 4)
	for idx := range frames {
		frames[idx] = pdumptest.Frame(t, pdumptest.MinFrameSize, byte(idx+1))
	}
	fixture.capture.Write(0, frames[:2]...)
	stream.requireSending(t)
	fixture.capture.Write(0, frames[2:]...)
	fixture.capture.Unlink()
	stream.letGo()

	select {
	case err := <-ended:
		require.ErrorIs(t, err, stream.failure)
	case <-ctx.Done():
		t.Fatal("the read did not end after a send failure")
	}

	// Decode only after both sends have used the same builder.
	require.Len(t, stream.sent, 2)
	for idx, message := range stream.sent {
		batch := fbtest.Receive(message)
		require.Equal(t, 2, batch.RecordsLength())
		for pos := range batch.RecordsLength() {
			var record ringfb.Record
			require.True(t, batch.Records(&record, pos))
			requireRecord(t, &record, frames[2*idx+pos][:16])
		}
	}
	require.NoError(t, fixture.delete(t, "captures"))
}
