package cmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type slowStore struct{ failures, calls int }

func (s *slowStore) LoadExistingDevices(context.Context) error {
	if s.calls++; s.calls <= s.failures {
		return errors.New("database is locked")
	}
	return nil
}

func TestTheSavedDevicesAreLoadedBeforeServing(t *testing.T) {
	saved := loadDevicesPause
	loadDevicesPause = time.Millisecond
	t.Cleanup(func() { loadDevicesPause = saved })
	s := &slowStore{failures: 3}
	loadDevices(context.Background(), s)
	require.Equal(t, 4, s.calls)
	s = &slowStore{failures: 1000}
	loadDevices(context.Background(), s)
	require.Equal(t, loadDevicesTries, s.calls, "it does not wait for ever")
}
