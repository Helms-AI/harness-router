package ingress_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/media"
)

type receiptWorker struct{}

func (receiptWorker) Ready(string) bool { return true }
func (receiptWorker) Render(ctx context.Context, home string, r media.Request, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	img := image.NewNRGBA(image.Rect(0, 0, r.Size, r.Size))
	img.SetNRGBA(0, 0, color.NRGBA{R: uint8(r.Seed), A: 255})
	return png.Encode(out, img)
}

func TestCompletedImageJobAgreesAcrossReceiptAndCLIOperation(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("image publication requires a supported local filesystem backend")
	}
	const size = 64
	model := "fixture/receipt-" + config.Random()[:12]
	if err := media.RegisterWorker(config.ImageWorkerCapability{Version: 1, ID: model, Protocol: "receiptfixture", WireModel: "fixture/receipt", SquareSizes: []int{size}}, receiptWorker{}); err != nil {
		t.Fatal(err)
	}
	api, routing := system(t, map[string]config.Model{"worker": backend("http://127.0.0.1:1", "chat")}, "worker")
	t.Cleanup(api.Close)
	dashboard := httptest.NewServer(api.UI)
	defer dashboard.Close()
	makeJob := func(seed int64) (string, media.Job) {
		t.Helper()
		ws, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		req := media.Request{Model: model, Size: size, Seed: seed, Harness: "codex", WorkType: "logo", Reason: "Image was requested", Prompt: "private synthetic illustration", IdempotencyKey: "same-request"}
		j, err := api.Media.Submit(ws, req)
		if err != nil {
			t.Fatal(err)
		}
		until := time.Now().Add(5 * time.Second)
		for time.Now().Before(until) {
			j, err = api.Media.Get(ws, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			if j.Status == "succeeded" {
				return ws, j
			}
			if j.Status == "failed" || j.Status == "canceled" {
				t.Fatal(j)
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("image job did not finish")
		return "", media.Job{}
	}
	a, ja := makeJob(31)
	b, jb := makeJob(72)
	if ja.ID == jb.ID || ja.Artifact == "" || ja.Attempts != 1 {
		t.Fatal(ja, jb)
	}
	token := func(ws, id string) string {
		t.Helper()
		u, err := url.Parse(api.UI.JobLink(dashboard.URL, ws, id))
		if err != nil {
			t.Fatal(err)
		}
		q, err := url.ParseQuery(u.Fragment)
		if err != nil || q.Get("job") != id || q.Get("receipt") == "" {
			t.Fatal(q, err)
		}
		return q.Get("receipt")
	}
	getReceipt := func(id, action, receipt string) (int, http.Header, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, dashboard.URL+"/api/jobs/"+id+action, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Harness-Router-Receipt", receipt)
		res, err := dashboard.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, res.Header, out
	}
	operate := func(ws, action string, args map[string]any) (int, []byte) {
		t.Helper()
		n, _, out := call(t, routing, "/_router/operate", obj{"cwd": ws, "command": "jobs", "action": action, "arguments": args})
		return n, out
	}
	for _, tc := range []struct {
		ws, foreign string
		job, other  media.Job
	}{{a, b, ja, jb}, {b, a, jb, ja}} {
		current := tc.job
		tokenHere := token(tc.ws, current.ID)
		n, _, receipt := getReceipt(current.ID, "", tokenHere)
		code, read := operate(tc.ws, "get", map[string]any{"id": current.ID})
		if n != 200 || code != 200 {
			t.Fatal(n, code, string(receipt), string(read))
		}
		for _, encoded := range [][]byte{receipt, read} {
			var row media.Job
			if err := json.Unmarshal(encoded, &row); err != nil || !reflect.DeepEqual(row, current) || bytes.Contains(encoded, []byte("private synthetic illustration")) {
				t.Fatalf("job view %s: %v", encoded, err)
			}
		}
		for _, args := range []map[string]any{{}, {"limit": 10}} {
			n, listing := operate(tc.ws, "list", args)
			var page media.Page
			if n != 200 || json.Unmarshal(listing, &page) != nil || len(page.Jobs) != 1 || !reflect.DeepEqual(page.Jobs[0], current) || strings.Contains(string(listing), tc.other.ID) {
				t.Fatalf("workspace job page %d %s", n, listing)
			}
		}
		if n, _ := operate(tc.ws, "list", map[string]any{"limit": 0}); n != 400 {
			t.Fatalf("explicit zero page size returned %d", n)
		}
		n, header, raw := getReceipt(current.ID, "/preview", tokenHere)
		im, err := png.Decode(bytes.NewReader(raw))
		if n != 200 || header.Get("Content-Type") != "image/png" || err != nil || im.Bounds().Dx() != size || im.Bounds().Dy() != size {
			t.Fatalf("invalid receipt PNG %d %v", n, err)
		}
		r, _, _, _ := im.At(0, 0).RGBA()
		if r != uint32(current.Seed)*257 {
			t.Fatal("receipt returned another job's artifact", r, current.Seed)
		}
		if n, foreign := operate(tc.foreign, "get", map[string]any{"id": current.ID}); n != 404 || bytes.Contains(foreign, []byte(current.Artifact)) {
			t.Fatalf("foreign job metadata %d %s", n, foreign)
		}
		if n, _, _ := getReceipt(tc.other.ID, "", tokenHere); n != 401 {
			t.Fatal("receipt was reusable for another job", n)
		}
		if n, _, _ := getReceipt(current.ID, "", token(tc.foreign, current.ID)); n != 404 {
			t.Fatal("dashboard reached a foreign workspace", n)
		}
	}
}
