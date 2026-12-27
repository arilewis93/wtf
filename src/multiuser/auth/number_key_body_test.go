package auth

import (
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func judge(t *testing.T, ctype, body string) bodyVerdict {
	t.Helper()
	app := fiber.New()
	c := app.AcquireCtx(&fasthttp.RequestCtx{})
	defer app.ReleaseCtx(c)
	c.Request().Header.SetContentType(ctype)
	c.Request().SetBodyString(body)
	return judgeBody(c, "d_1")
}

// Walking a body nested millions deep would take the whole server down: Go
// cannot recover from a stack that has run out.
func TestADeeplyNestedBodyIsRefusedNotWalked(t *testing.T) {
	const jsonType = "application/json"
	for _, open := range []string{"[", `{"a":`} {
		require.Equal(t, bodyUnreadable, judgeJSON([]byte(strings.Repeat(open, 6_000_000)), "d_1"))
	}
	for depth, want := range map[int]bodyVerdict{32: bodyFine, 33: bodyUnreadable} {
		require.Equal(t, want, judge(t, jsonType, strings.Repeat("[", depth)+strings.Repeat("]", depth)), depth)
	}
	require.Equal(t, bodyFine, judge(t, jsonType, `{"message":"`+strings.Repeat("a", 500_000)+`"}`))
	require.Equal(t, bodyTooLarge, judge(t, jsonType, `{"message":"`+strings.Repeat("a", 1<<20)+`"}`))
	require.Equal(t, bodyTooLarge, judge(t, "application/x-www-form-urlencoded", "message="+strings.Repeat("a", 1<<20)))
}
