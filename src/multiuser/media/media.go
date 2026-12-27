// Package media removes a device's downloaded-media folder.
//
// It is a leaf package (imports nothing else under multiuser) on purpose:
// both account.Deleter (deleting a whole account) and owners.ScopedDevices
// (unlinking a single number) need to clean up the same folder, and account
// and owners must not import each other.
package media

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/sirupsen/logrus"
)

// RemoveDevice removes <root>/<deviceID>, the folder a device's downloaded
// media lands in ("<root>/<device id>", e.g. "statics/media/<device id>" in
// production), only when that path is a direct child of root. A symlink
// there is unlinked, not followed, never traversed. An empty root or an
// already-missing folder are both done already (nil).
func RemoveDevice(root, deviceID string) error {
	dir := deviceDir(root, deviceID)
	if dir == "" {
		return nil
	}
	return os.RemoveAll(dir)
}

// QRCodeDir is the folder inside a device's own that its login QR images are in.
const QRCodeDir = "qrcode"

// ClearMessages is RemoveDevice without the login QR images: one may be on
// screen, waiting to be scanned.
func ClearMessages(root, deviceID string) error {
	dir := deviceDir(root, deviceID)
	if dir == "" {
		return nil
	}
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() { // a symlink is unlinked, not followed
		return os.Remove(dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	kept := false
	for _, e := range entries {
		if e.Name() == QRCodeDir {
			kept = true
			continue
		}
		errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	if !kept && errors.Join(errs...) == nil {
		_ = os.Remove(dir) // only succeeds while it is empty
	}
	return errors.Join(errs...)
}

// deviceDir is <root>/<deviceID>, or "" when there is no root or the id does
// not name a direct child of it.
func deviceDir(root, deviceID string) string {
	if root == "" {
		return ""
	}
	cleanRoot := filepath.Clean(root)
	dir := filepath.Join(cleanRoot, deviceID)
	if deviceID == "" || deviceID == "." || deviceID == ".." ||
		strings.ContainsAny(deviceID, `/\`) || filepath.Dir(dir) != cleanRoot || filepath.Base(dir) != deviceID {
		logrus.Warnf("[WTF] media cleanup: refusing media path for device id %q (not directly under the media root)", deviceID)
		return ""
	}
	return dir
}
