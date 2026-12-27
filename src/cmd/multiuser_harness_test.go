package cmd

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser"
	uimcp "github.com/aldinokemal/go-whatsapp-web-multidevice/ui/mcp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/upload"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/usecase"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
)

const muTestPublicURL = "https://wtf.test"

// newMultiUserApp is the server's own app (buildRestApp) in multi-user mode, over
// temporary databases. Devices d_alice and d_bob
// exist; nobody owns them yet. mcpDeps are the usecases behind the MCP tools.
func newMultiUserApp(t *testing.T, mcpDeps uimcp.Deps) (*fiber.App, *multiuser.Runtime, *whatsapp.DeviceManager) {
	return newMultiUserAppWith(t, mcpDeps, nil)
}

func newMultiUserAppWith(t *testing.T, mcpDeps uimcp.Deps, mod func(*multiuser.Settings)) (*fiber.App, *multiuser.Runtime, *whatsapp.DeviceManager) {
	t.Helper()
	savedMU, savedDB, savedMedia := config.MultiUserEnabled, config.McpOAuthDBURI, config.PathMedia
	t.Cleanup(func() { config.MultiUserEnabled, config.McpOAuthDBURI, config.PathMedia = savedMU, savedDB, savedMedia })
	config.MultiUserEnabled = true
	config.McpOAuthDBURI = "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "oauth.db"))
	config.PathMedia = filepath.Join(t.TempDir(), "media")

	dm := whatsapp.NewDeviceManager(nil, nil, nil)
	for _, id := range []string{"d_alice", "d_bob"} {
		_, err := dm.CreateDevice(context.Background(), id)
		require.NoError(t, err)
	}
	s := multiuser.Settings{Enabled: true, DBURI: "file:" + filepath.Join(t.TempDir(), "a.db"), ProductName: "WTF",
		PublicURL: muTestPublicURL, SessionSecret: []byte("0123456789abcdef0123456789abcdef"), Superadmins: map[string]bool{},
		MCPEnabled: true, MCPClientHosts: []string{"claude.ai"}}
	if mod != nil {
		mod(&s)
	}
	savedDevices, savedStorages, savedUploads := deviceUsecase, config.PathStorages, uploadStore
	t.Cleanup(func() { deviceUsecase, config.PathStorages, uploadStore = savedDevices, savedStorages, savedUploads })
	uploadStore = upload.NewStore(t.TempDir())
	deviceUsecase, config.PathStorages = usecase.NewDeviceService(dm, nil), t.TempDir()
	built, err := buildRestApp(context.Background(), dm, s, mcpDeps)
	require.NoError(t, err)
	t.Cleanup(built.close)
	return built.app, built.multiUser, dm
}
