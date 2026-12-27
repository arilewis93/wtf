package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"strings"
	"unicode"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	"github.com/gofiber/fiber/v3"
)

const (
	hereDevice = "/devices/" // followed by the key's own device id
	deviceHead = "X-Device-Id"
)

// numberKeyMay is everything a one-number key (store.ScopeNumber) may do, by
// exact method and path. Nothing else is allowed, whatever is added to the
// app later: add a line here to allow it. "{own}" is the key's own number.
var numberKeyMay = map[string]bool{
	"GET /devices":              true,
	"GET /devices/{own}":        true,
	"GET /devices/{own}/status": true,
	"GET /user/check":           true,
	"POST /send/message":        true,
	"POST /send/image":          true,
	"POST /send/file":           true,
	"POST /send/video":          true,
	"POST /send/sticker":        true,
	"POST /send/contact":        true,
	"POST /send/link":           true,
	"POST /send/location":       true,
	"POST /send/audio":          true,
	"POST /send/poll":           true,
	"DELETE /api-keys/current":  true,
}

// OneNumberKey is the one place that decides what a one-number key may do.
// Mount it before every route of the app: it judges the request before a page,
// /mcp, an admin route or anything else can answer, and requests without such
// a key pass untouched.
//
//   - A dead key, or one whose user is not active: 401.
//   - Anything outside numberKeyMay: 403 KEY_SCOPE_REFUSED.
//   - Any other number named, in the path, a header, the query or the body:
//     404. When none is named, its own is filled in.
//
// livePhone returns the number a slot holds right now ("" when unknown). A key
// made for another number is revoked on the spot.
func (m *Manager) OneNumberKey(livePhone func(deviceID string) string) fiber.Handler {
	return func(c fiber.Ctx) error {
		raw, ok := bearerAPIKey(c.Get(fiber.HeaderAuthorization))
		if !ok {
			return c.Next()
		}
		u, key, err := m.st.UserByAPIKey(c.Context(), raw)
		if errors.Is(err, store.ErrNotFound) {
			return c.Next() // no such key: worth nothing to anything below
		}
		if err != nil {
			return refuseKey(c, fiber.StatusInternalServerError, "INTERNAL_ERROR", "could not check your API key")
		}
		if key.Scope != store.ScopeNumber {
			return c.Next()
		}
		invalid := func() error {
			c.Set(fiber.HeaderWWWAuthenticate, `Bearer realm="wtf"`)
			return refuseKey(c, fiber.StatusUnauthorized, "INVALID_API_KEY", "this API key is not valid")
		}
		if u.Status != store.StatusActive || key.DeviceID == "" {
			return invalid()
		}
		if live := livePhone(key.DeviceID); live != "" && live != key.DevicePhone {
			_ = m.st.RevokeAPIKey(c.Context(), u.ID, key.ID)
			return invalid()
		}

		path := c.Path()
		if id, rest, ok := pathDevice(path); ok {
			if !numberKeyMay[c.Method()+" "+hereDevice+"{own}"+rest] {
				return refuseScope(c)
			}
			if id != key.DeviceID {
				return deviceNotFound(c)
			}
		} else if !numberKeyMay[c.Method()+" "+path] {
			return refuseScope(c)
		}

		for _, v := range c.Request().Header.PeekAll(deviceHead) {
			if len(v) > 0 && string(v) != key.DeviceID {
				return deviceNotFound(c)
			}
		}
		query := c.Request().URI().QueryArgs()
		var drop []string
		for k, v := range query.All() {
			if namesDevice(string(k)) {
				if len(v) > 0 && string(v) != key.DeviceID {
					return deviceNotFound(c)
				}
				drop = append(drop, string(k))
			}
		}
		switch judgeBody(c, key.DeviceID) {
		case bodyOtherDevice:
			return deviceNotFound(c)
		case bodyScheduled:
			return refuseKey(c, fiber.StatusForbidden, "KEY_SCOPE_REFUSED", "this key cannot schedule a message; send it now")
		case bodyUnreadable:
			return refuseKey(c, fiber.StatusBadRequest, "BAD_REQUEST", "send the body as valid JSON or as a form")
		}

		// From here on the request names this number and no other.
		for _, k := range drop {
			query.Del(k)
		}
		c.Request().Header.Set(deviceHead, key.DeviceID)
		c.SetContext(withOnlyDevice(c.Context(), key.DeviceID))
		return c.Next()
	}
}

// pathDevice splits "/devices/{id}" and "/devices/{id}/rest".
func pathDevice(path string) (id, rest string, ok bool) {
	tail, ok := strings.CutPrefix(path, hereDevice)
	if !ok || tail == "" || tail[0] == '/' {
		return "", "", false
	}
	id, rest, more := strings.Cut(tail, "/")
	if more {
		rest = "/" + rest
	}
	return id, rest, true
}

type bodyVerdict int

const (
	bodyFine bodyVerdict = iota
	bodyOtherDevice
	bodyScheduled
	bodyUnreadable
)

// judgeBody looks through every field of the body, in the three forms the send
// routes are called with. One it cannot read whole is not let through: it could
// say something the route would understand and this did not.
func judgeBody(c fiber.Ctx, own string) bodyVerdict {
	raw := c.Request().Body()
	if len(raw) == 0 {
		return bodyFine
	}
	if len(c.Request().Header.ContentEncoding()) > 0 {
		return bodyUnreadable
	}
	kind, _, err := mime.ParseMediaType(c.Get(fiber.HeaderContentType))
	if err != nil {
		return bodyUnreadable
	}
	switch kind {
	case fiber.MIMEApplicationJSON:
		return judgeJSON(raw, own)
	case fiber.MIMEApplicationForm:
		for k, v := range c.Request().PostArgs().All() {
			if got := judgeField(string(k), string(v), own); got != bodyFine {
				return got
			}
		}
		return bodyFine
	case fiber.MIMEMultipartForm:
		form, err := c.MultipartForm()
		if err != nil {
			return bodyUnreadable
		}
		for k, vs := range form.Value {
			for _, v := range vs {
				if got := judgeField(k, v, own); got != bodyFine {
					return got
				}
			}
		}
		for k := range form.File {
			if judgeField(k, "a file", own) != bodyFine {
				return bodyUnreadable
			}
		}
		return bodyFine
	}
	return bodyUnreadable
}

// judgeJSON walks the tokens rather than decoding to a map, so a key written
// twice is seen twice.
func judgeJSON(raw []byte, own string) bodyVerdict {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	verdict := bodyFine
	note := func(v bodyVerdict) {
		if verdict == bodyFine {
			verdict = v
		}
	}
	var value func(name string) error
	value = func(name string) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		d, nested := tok.(json.Delim)
		if !nested {
			switch v := tok.(type) {
			case nil:
			case string:
				note(judgeField(name, v, own))
			default:
				note(judgeField(name, "not a string", own))
			}
			return nil
		}
		note(judgeField(name, "not a string", own))
		for dec.More() {
			if d == '{' {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				if err := value(k.(string)); err != nil {
					return err
				}
			} else if err := value(""); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	}
	if err := value(""); err != nil {
		return bodyUnreadable
	}
	if _, err := dec.Token(); err != io.EOF {
		return bodyUnreadable
	}
	return verdict
}

func judgeField(name, value, own string) bodyVerdict {
	switch {
	case value == "":
	case namesDevice(name) && value != own:
		return bodyOtherDevice
	case strings.HasSuffix(plainName(name), "scheduledat"):
		return bodyScheduled
	}
	return bodyFine
}

func namesDevice(field string) bool { return strings.HasSuffix(plainName(field), "deviceid") }

// plainName folds a field name to its letters, so device_id, DeviceID,
// a[device_id] and spellings the decoders treat as equal all read the same.
func plainName(s string) string {
	return strings.Map(func(r rune) rune {
		if r = unicode.ToLower(unicode.ToUpper(r)); r < 'a' || r > 'z' {
			return -1
		}
		return r
	}, s)
}

func refuseKey(c fiber.Ctx, status int, code, message string) error {
	return c.Status(status).JSON(fiber.Map{"status": status, "code": code, "message": message})
}

func refuseScope(c fiber.Ctx) error {
	return refuseKey(c, fiber.StatusForbidden, "KEY_SCOPE_REFUSED",
		"this key can only send from its own number, look up numbers and read its number's status")
}

func deviceNotFound(c fiber.Ctx) error {
	return refuseKey(c, fiber.StatusNotFound, "NOT_FOUND", "device not found")
}
