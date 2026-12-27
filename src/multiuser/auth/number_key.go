package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"regexp"
	"strings"
	"unicode"

	domainSend "github.com/aldinokemal/go-whatsapp-web-multidevice/domains/send"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/multiuser/store"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/gofiber/fiber/v3"
	"github.com/sirupsen/logrus"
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
	"POST /send/link":           true,
	"DELETE /api-keys/current":  true,
}

// numberKeyFields are the body fields such a key may fill in, by plainName.
// "phone", the device id and the schedule have rules of their own in
// judgeField. Everything else is refused, so a field added to a send later is
// too: reply_message_id would quote what is stored here for the number.
var numberKeyFields = map[string]bool{
	"message": true, "linkpreview": true,
	"caption": true, "link": true,
	"image": true, "imageurl": true, "viewonce": true, "compress": true, "hd": true,
	"duration": true, "isforwarded": true,
}

const (
	bodyMaxDepth = 32
	// bodyMaxText is room for the longest text WhatsApp takes, every letter of it
	// escaped. A form with a picture is read elsewhere and held to the app's limit.
	bodyMaxText = 512 << 10
)

// OneNumberKey is the one place that decides what a one-number key may do.
// Mount it before every route of the app: it judges the request before a page,
// /mcp, an admin route or anything else can answer, and requests without such
// a key pass untouched.
//
//   - A dead key, or one whose user is not active: 401.
//   - Anything outside numberKeyMay: 403 KEY_SCOPE_REFUSED.
//   - Any other number named, in the path, a header, the query or the body:
//     404. When none is named, its own is filled in.
//   - A send to anything but a phone number, or with a field not in
//     numberKeyFields: 403.
//   - What fails inside is told without its details, which name files here and
//     addresses in this network.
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
		for k, v := range c.Request().URI().QueryArgs().All() {
			if namesDevice(string(k)) && len(v) > 0 && string(v) != key.DeviceID {
				return deviceNotFound(c)
			}
		}
		switch judgeBody(c, key.DeviceID) {
		case bodyOtherDevice:
			return deviceNotFound(c)
		case bodyScheduled:
			return refuseKey(c, fiber.StatusForbidden, "KEY_SCOPE_REFUSED", "this key cannot schedule a message; send it now")
		case bodyRecipient:
			return refuseKey(c, fiber.StatusForbidden, "KEY_SCOPE_REFUSED", "this key can only send to a phone number, written as digits with the country code")
		case bodyField:
			return refuseKey(c, fiber.StatusForbidden, "KEY_SCOPE_REFUSED", "this key can only send a text, a link or a picture: no reply_message_id, no mentions and no other extra fields")
		case bodyTooLarge:
			return refuseKey(c, fiber.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "this is too long to send")
		case bodyUnreadable:
			return refuseKey(c, fiber.StatusBadRequest, "BAD_REQUEST", "send the body as valid JSON or as a form")
		}

		// From here on this number is the only one there is: owners.Resolver
		// fills it in when none was named.
		c.SetContext(domainSend.WithoutMentions(WithOnlyDevice(c.Context(), key.DeviceID)))
		return withoutDetails(c)
	}
}

// withoutDetails runs the rest of the app and replaces the text of what failed
// inside it. A refusal (4xx) keeps its text, and so does LOOKUP_FAILED.
func withoutDetails(c fiber.Ctx) error {
	const plain = "This could not be done. Check what you sent and try again."
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		status, code := fiber.StatusInternalServerError, "INTERNAL_SERVER_ERROR"
		if e, ok := p.(pkgError.GenericError); ok {
			status, code = e.StatusCode(), e.ErrCode()
		}
		if p == context.DeadlineExceeded || p == pkgError.ErrLookupFailed || status < fiber.StatusInternalServerError {
			panic(p) // middleware.Recovery answers it
		}
		logrus.Errorf("[WTF] a one-number key's request failed on %s: %v", c.Path(), p)
		_ = refuseKey(c, status, code, plain)
	}()
	err := c.Next()
	if err != nil {
		status := fiber.StatusInternalServerError
		if fe := (*fiber.Error)(nil); errors.As(err, &fe) {
			status = fe.Code
		}
		if status < fiber.StatusInternalServerError {
			return err
		}
		logrus.WithError(err).Errorf("[WTF] a one-number key's request failed on %s", c.Path())
		return refuseKey(c, status, "INTERNAL_SERVER_ERROR", plain)
	}
	return nil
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

// bodyVerdict is in order of weight: of two things wrong with a body the higher
// one is answered.
type bodyVerdict int

const (
	bodyFine bodyVerdict = iota
	bodyField
	bodyRecipient
	bodyScheduled
	bodyOtherDevice
	bodyUnreadable
	bodyTooLarge
)

// judgeBody looks through every field of the body, in the three forms the send
// routes are called with. One it cannot read whole is not let through: it could
// say something the route would understand and this did not.
func judgeBody(c fiber.Ctx, own string) bodyVerdict {
	raw := c.Request().Body()
	if len(raw) == 0 {
		if c.Method() == fiber.MethodPost { // a send with nothing to send, or cut off on the way
			return bodyUnreadable
		}
		return bodyFine
	}
	if len(c.Request().Header.ContentEncoding()) > 0 {
		return bodyUnreadable
	}
	kind, _, err := mime.ParseMediaType(c.Get(fiber.HeaderContentType))
	if err != nil {
		return bodyUnreadable
	}
	if kind != fiber.MIMEMultipartForm && len(raw) > bodyMaxText {
		return bodyTooLarge
	}
	verdict := bodyFine
	switch kind {
	case fiber.MIMEApplicationJSON:
		return judgeJSON(raw, own)
	case fiber.MIMEApplicationForm:
		for k, v := range c.Request().PostArgs().All() {
			verdict = max(verdict, judgeField(string(k), string(v), own))
		}
		return verdict
	case fiber.MIMEMultipartForm:
		form, err := c.MultipartForm()
		if err != nil {
			return bodyUnreadable
		}
		for k, vs := range form.Value {
			for _, v := range vs {
				verdict = max(verdict, judgeField(k, v, own))
			}
		}
		for k := range form.File {
			if k != "image" {
				verdict = max(verdict, bodyField)
			}
		}
		return verdict
	}
	return bodyUnreadable
}

// judgeJSON walks the tokens rather than decoding to a map, so a key written
// twice is seen twice. What stands in a list is judged under the list's name.
func judgeJSON(raw []byte, own string) bodyVerdict {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	verdict := bodyFine
	var value func(name string, depth int) error
	value = func(name string, depth int) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		d, nested := tok.(json.Delim)
		if !nested {
			if tok != nil && tok != false { // these two say nothing
				verdict = max(verdict, judgeField(name, fmt.Sprint(tok), own))
			}
			return nil
		}
		// Go cannot recover from a stack that has run out, so this must end.
		if depth > bodyMaxDepth {
			return errors.New("nested too deep")
		}
		for dec.More() {
			under := name
			if d == '{' {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				under = k.(string)
			}
			if err := value(under, depth+1); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	}
	if err := value("", 1); err != nil {
		return bodyUnreadable
	}
	if _, err := dec.Token(); err != io.EOF {
		return bodyUnreadable
	}
	return verdict
}

// judgeField judges a value under every spelling of its name that a send could
// read it by, so the recipient it sees is the one the send goes to.
func judgeField(name, value, own string) bodyVerdict {
	plain := plainName(name)
	switch {
	case value == "":
	case namesDevice(name):
		if value != own {
			return bodyOtherDevice
		}
	case strings.HasSuffix(plain, "scheduledat"):
		return bodyScheduled
	case strings.HasSuffix(plain, "phone"):
		if !phoneRecipient.MatchString(value) {
			return bodyRecipient
		}
	case !numberKeyFields[plain]:
		return bodyField
	}
	return bodyFine
}

// phoneRecipient is a person's number as a send takes it. Sixteen digits or
// more would be read as a group (utils.SanitizePhone).
var phoneRecipient = regexp.MustCompile(`^[0-9]{1,15}(@s\.whatsapp\.net)?$`)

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
		"this key can only send texts, links and pictures from its own number, look up numbers and read its number's status")
}

func deviceNotFound(c fiber.Ctx) error {
	return refuseKey(c, fiber.StatusNotFound, "NOT_FOUND", "device not found")
}
