package web

import (
	"context"
	"database/sql"
	"image"
	"image/png"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	domainApp "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/app"
	domainChatStorage "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/chatstorage"
	domainDevice "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/device"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/chatstorage"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/infrastructure/whatsapp"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/owners"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/sqlite"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/usecase"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"go.mau.fi/whatsmeow"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

// qrDevices is the real device usecase with WhatsApp's half of a login played
// here: a code is an image in the number's own folder, as the real one is.
type qrDevices struct {
	domainDevice.IDeviceUsecase
	media string
}

func (d qrDevices) LoginDevice(_ context.Context, id string) (domainApp.LoginResponse, error) {
	path := filepath.Join(d.media, id, "qrcode", "scan-qr.png")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return domainApp.LoginResponse{}, err
	}
	f, err := os.Create(path)
	if err != nil {
		return domainApp.LoginResponse{}, err
	}
	defer f.Close()
	return domainApp.LoginResponse{ImagePath: path, Duration: 60}, png.Encode(f, image.NewGray(image.Rect(0, 0, 280, 280)))
}
func (d qrDevices) CurrentLoginAttempt(_ context.Context, id string) (domainApp.LoginResponse, bool, error) {
	path := filepath.Join(d.media, id, "qrcode", "scan-qr.png")
	_, err := os.Stat(path)
	return domainApp.LoginResponse{ImagePath: path, Duration: 60}, err == nil, nil
}
func (d qrDevices) LoginDeviceWithCode(context.Context, string, string) (string, error) {
	return "ABCD-EFGH", nil
}

// TestPreviewLive drives the Send only controls in a real browser
// (preview/send-only.js) against the real pages, owner checks and storage.
// Skipped unless WTF_PREVIEW_LIVE names a folder for its screenshots.
func TestPreviewLive(t *testing.T) {
	out := os.Getenv("WTF_PREVIEW_LIVE")
	if out == "" {
		t.Skip("set WTF_PREVIEW_LIVE to a folder for the screenshots")
	}
	for _, viewport := range []string{"phone", "desktop"} {
		t.Run(viewport, func(t *testing.T) {
			db, err := sql.Open(sqlite.DriverName, sqlite.FormatChatStorageURI("file:"+filepath.Join(t.TempDir(), "chat.db"), true, true))
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			repo := chatstorage.NewStorageRepository(db)
			require.NoError(t, repo.InitializeSchema())
			dm := whatsapp.NewDeviceManager(nil, nil, repo)
			media := t.TempDir()

			e := newEnv(t)
			scoped := owners.NewScopedDevicesCapped(qrDevices{usecase.NewDeviceService(dm, nil), media}, e.st, nil, media)
			e.d.Devices = scoped
			app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler(e.d)})
			app.Get("/test/state/:id", func(c fiber.Ctx) error {
				rec, err := repo.GetDeviceRecord(c.Params("id"))
				if err != nil || rec == nil {
					return fiber.ErrNotFound
				}
				n, err := repo.CountDeviceContent(rec.DeviceID, domainChatStorage.SendOnlyScope{})
				if err != nil {
					return err
				}
				return c.JSON(map[string]any{"send_only": rec.SendOnly, "stored": n})
			})
			app.Use(e.d.Auth.Middleware())
			Mount(app, e.d)
			ck, me := signedIn(t, e, "+27825550100")
			ctx := context.Background()
			require.NoError(t, e.st.SetMaxDevices(ctx, me, 9))

			work := types.NewJID("15555550142", types.DefaultUserServer)
			dm.AddDevice(whatsapp.NewDeviceInstance("d_work", &whatsmeow.Client{Store: &waStore.Device{ID: &work, PushName: "Acme Support"}}, repo))
			for _, id := range []string{"d_slot", "d_old"} {
				_, err := dm.CreateDevice(ctx, id)
				require.NoError(t, err)
			}
			for _, id := range []string{"d_work", "d_slot", "d_old"} {
				require.NoError(t, e.st.SetOwner(ctx, id, me))
			}
			for _, key := range []string{work.String(), "d_old"} {
				require.NoError(t, repo.StoreMessage(&domainChatStorage.Message{ID: "m1", ChatJID: "27839990000@s.whatsapp.net", DeviceID: key,
					Sender: key, Content: "hello", Timestamp: time.Now()}))
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
			t.Cleanup(func() { _ = app.Shutdown() })
			_, port, _ := net.SplitHostPort(ln.Addr().String())
			script(t, out, viewport, "http://localhost:"+port, ck)
		})
	}
}

func script(t *testing.T, out, viewport, base string, ck *http.Cookie) {
	t.Helper()
	cmd := exec.Command("node", "preview/send-only.js", base, viewport, out)
	cmd.Env = append(os.Environ(), "WTF_COOKIE_NAME="+ck.Name, "WTF_COOKIE_VALUE="+ck.Value)
	b, err := cmd.CombinedOutput()
	t.Logf("%s", b)
	require.NoError(t, err)
}
