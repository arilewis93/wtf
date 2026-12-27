package whatsapp

import (
	"errors"
	"testing"

	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	"github.com/stretchr/testify/require"
)

// slowSetting runs meanwhile between the moment the setting is read and the
// moment the reader hears of it.
type slowSetting struct {
	domainChatStorage.IChatStorageRepository
	on, broken bool
	meanwhile  func()
}

func (s *slowSetting) DeviceSendOnly(...string) (bool, bool, error) {
	if s.broken {
		return false, false, errors.New("disk I/O error")
	}
	on := s.on
	if f := s.meanwhile; f != nil {
		s.meanwhile = nil
		f()
	}
	return on, true, nil
}

func (s *slowSetting) SetDeviceSendOnly(_ string, on bool, _ domainChatStorage.SendOnlyScope) error {
	s.on = on
	return nil
}

func (s *slowSetting) SaveDeviceRecord(*domainChatStorage.DeviceRecord) error { return nil }

// A read of "off" that finishes after somebody turned it on must not be what is
// remembered: the next read that fails would then store private messages.
func TestAnOlderOffDoesNotReplaceANewerOn(t *testing.T) {
	repo := &slowSetting{}
	m := NewDeviceManager(nil, nil, repo)
	inst := NewDeviceInstance("d_1", nil, repo)
	m.AddDevice(inst)
	for range 2 { // the first time nothing is remembered yet
		repo.on = false
		repo.meanwhile = func() {
			require.NoError(t, m.SetSendOnly("d_1", true, domainChatStorage.SendOnlyScope{NumberShared: true}))
		}
		require.True(t, SendOnly(inst), "it is on by the time this answers")
		repo.broken = true
		require.True(t, SendOnly(inst))
		repo.broken = false
	}
	// The other way round it does turn off.
	require.NoError(t, m.SetSendOnly("d_1", false, domainChatStorage.SendOnlyScope{}))
	require.False(t, SendOnly(inst))
	repo.broken = true
	require.False(t, SendOnly(inst))
}
