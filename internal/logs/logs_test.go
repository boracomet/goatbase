package logs

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBuffer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	b := New(3)
	r := gin.New()
	r.Use(b.Middleware)
	r.NoRoute(func(c *gin.Context) { c.Header("sb-error-code", "X"); c.String(404, "body") })
	for _, p := range []string{"/rest/v1/a?id=eq.1&apikey=SECRET", "/auth/v1/verify?token=SECRET", "/project/default", "/storage/v1/x?token=SECRET", "/functions/v1/f", "/restful/other"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
	}
	l := b.List(10, func(*Entry) bool { return true })
	if len(l) != 3 || l[0].Path != "/functions/v1/f" || l[2].Path != "/auth/v1/verify" || l[0].Status != 404 || l[0].Code != "X" {
		t.Fatalf("%+v", l)
	}
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/rest/v1/a?id=eq.1&apikey=SECRET", nil))
	for _, e := range b.List(10, func(*Entry) bool { return true }) {
		if strings.Contains(e.Path+e.Query, "SECRET") {
			t.Fatal("a key was recorded", e)
		}
	}
	if q := b.List(1, func(*Entry) bool { return true })[0].Query; q != "id=eq.1" {
		t.Fatal(q)
	}
	var off *Buffer = New(0)
	c := gin.New()
	c.Use(off.Middleware)
	c.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/rest/v1/a", nil))
}
