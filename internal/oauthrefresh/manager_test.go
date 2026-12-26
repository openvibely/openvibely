package oauthrefresh

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestScheduleBackoffAndReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := time.Now()
		var delays []time.Duration
		Schedule(ctx, 15*time.Minute, func(startup bool) error {
			require.Equal(t, len(delays) == 0, startup)
			delays = append(delays, time.Since(last)/time.Minute)
			last = time.Now()
			switch len(delays) {
			case 7:
				return nil
			case 9:
				cancel()
			}
			return errors.New("temporary")
		})
		require.Equal(t, []time.Duration{0, 1, 2, 4, 8, 15, 15, 15, 1}, delays)
	})
}
