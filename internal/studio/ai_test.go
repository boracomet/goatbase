package studio

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gobibase/internal/config"

	"github.com/gin-gonic/gin"
)

func ask(t *testing.T, s *Studio, body string) (int, string) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/", s.assistant)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/", strings.NewReader(body)))
	return w.Code, w.Body.String()
}

func TestAssistant(t *testing.T) {
	turn := 0
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var in struct {
			Messages []aiMessage
			Tools    []any
		}
		if json.Unmarshal(b, &in); r.Header.Get("Authorization") != "Bearer k3y" || in.Messages[0].Role != "system" || len(in.Tools) != len(postgresTools) {
			t.Errorf("request: %s", b)
		}
		switch turn++; turn {
		case 1:
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"lo\",\"tool_calls\":[{\"index\":0,\"id\":\"a\",\"function\":{\"name\":\"load_knowledge\",\"arguments\":\"{\\\"topic\\\":\"}}]}}]}\n\n",
				"data: {\"choices\":[{\"finish_reason\":\"tool_calls\",\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"rls\\\"}\"}}]}}]}\n\ndata: [DONE]\n\n")
		case 2:
			if l := in.Messages[len(in.Messages)-1]; l.Role != "tool" || l.ToolCallID != "a" || !strings.Contains(l.Content, "policy") {
				t.Errorf("tool result: %+v", l)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"finish_reason\":\"tool_calls\",\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"b\",\"function\":{\"name\":\"execute_sql\",\"arguments\":\"{}\"}}]}}]}\n\ndata: [DONE]\n\n")
		case 3:
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n")
		default:
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":{"message":"bad key k3y"}}`)
		}
	}))
	defer ai.Close()
	s := &Studio{cfg: &config.Config{OpenAIKey: "k3y", OpenAIURL: ai.URL, Schemas: []string{"public"}}}
	const hi = `{"messages":[{"role":"user","content":"hi"}]}`
	if _, out := ask(t, s, hi); turn != 2 || !strings.Contains(out, `{"text":"Hel"}`) || !strings.Contains(out, `"ask":[{"id":"b"`) {
		t.Fatal(turn, out) // the query must wait for the user
	}
	if _, out := ask(t, s, hi); !strings.Contains(out, "interrupted") || strings.Contains(out, "keep") {
		t.Fatal(out)
	}
	if _, out := ask(t, s, hi); !strings.Contains(out, "bad key ***") {
		t.Fatal(out)
	}
	if code, _ := ask(t, s, `{"messages":[{"role":"system","content":"x"}]}`); code != 400 {
		t.Fatal(code)
	}
	if r := s.callTool(t.Context(), aiCall{Function: struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{"load_knowledge", `{"topic":"../../lints"}`}}); r != "Error: unknown topic" {
		t.Fatal(r)
	}
	s.cfg.OpenAIKey = "sk-proj-xxxxxxxx"
	if code, _ := ask(t, s, hi); code != 400 {
		t.Fatal(code)
	}
}
