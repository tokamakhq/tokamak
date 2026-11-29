package usagemeta

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// A session a caller read in its own walk of the body (passthrough's single
// parse) is returned by BodySession without decoding again, and
// remembering it does not touch ClientSessionKey.
func TestBodySessionReusesARememberedSession(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	RememberBodySession(c, "from-the-shape-walk")
	if got := BodySession(c, []byte(`{"prompt_cache_key":"would-parse-to-this"}`)); got != "from-the-shape-walk" {
		t.Fatalf("BodySession = %q, want the remembered session", got)
	}
	if _, set := c.Get(ClientSessionKey); set {
		t.Fatal("remembering must not set ClientSessionKey")
	}
	if s, ok := RememberedBodySession(c); !ok || s != "from-the-shape-walk" {
		t.Fatalf("RememberedBodySession = %q %v", s, ok)
	}
}
