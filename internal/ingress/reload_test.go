package ingress_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/config"
	"gopkg.in/yaml.v3"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReloadMaintainsLiveStreams(t *testing.T) {
	finish := make(chan struct{})
	old := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
			return
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	next := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"new","choices":[{"message":{"content":"new snapshot"}}]}`)
	})
	api, front := system(t, map[string]config.Model{"a": backend(old.URL, "chat")}, "a")
	v := chat("go")
	v["stream"] = true
	b, _ := json.Marshal(v)
	req, _ := http.NewRequest("POST", front.URL+"/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer test-bearer")
	res, e := front.Client().Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	rd := bufio.NewReader(res.Body)
	line, e := rd.ReadString('\n')
	if line != "data: first\n" || e != nil {
		t.Fatal(line, e)
	}
	c := *api.Config.Load()
	c.Models = map[string]config.Model{"a": backend(next.URL, "chat")}
	yamlConfig, _ := yaml.Marshal(c)
	if e = os.WriteFile(filepath.Join(api.Home, "config.yaml"), yamlConfig, 0600); e != nil {
		t.Fatal(e)
	}
	fixtureAttest(t, api.Home)
	code, _, b := call(t, front, "/_router/reload", obj{})
	if code != 200 {
		t.Fatal(code, string(b))
	}
	var ack struct {
		Revision string `json:"active_revision"`
		Verified bool   `json:"setup_verified"`
	}
	if err := json.Unmarshal(b, &ack); err != nil || ack.Revision != api.Config.Load().Revision() || !ack.Verified {
		t.Fatal("missing serving-revision acknowledgement", string(b), err)
	}
	code, _, b = call(t, front, "/v1/chat/completions", chat("new"))
	if code != 200 || !strings.Contains(string(b), "new snapshot") {
		t.Fatal(code, string(b))
	}
	close(finish)
	rest, e := io.ReadAll(rd)
	if e != nil || !strings.Contains(string(rest), "[DONE]") {
		t.Fatal(string(rest), e)
	}
}
