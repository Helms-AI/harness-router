package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestUsageUnknownAndReset(t *testing.T) {
	baseline := zeroUsage()
	if claudeUsage(nil) != nil || codexUsage(nil) != nil || acpUsage(nil) != nil {
		t.Fatal("invented missing usage")
	}
	if usageDelta(baseline, nil) != nil || usageDelta(nil, baseline) != nil {
		t.Fatal("resumed or missing totals cannot identify a turn")
	}
	one := int64(1)
	baseline.InputTokens = &one
	if usageDelta(zeroUsage(), baseline) != nil {
		t.Fatal("accepted counter reset")
	}
	max := int64(math.MaxInt64)
	if sumTokens(&max, &one) != nil {
		t.Fatal("overflow")
	}
	raw := object{"input_tokens": json.Number("3"), "output_tokens": json.Number("8"), "thinking_tokens": json.Number("5")}
	u := claudeUsage(raw)
	if u == nil || *u.InputTokens != 3 || *u.OutputTokens != 8 || *u.ThinkingTokens != 5 || u.CacheReadTokens != nil {
		t.Fatal("incorrect Claude breakdown")
	}
}

func generationFixture(in, out, read, write, thinking uint64) []byte {
	var usage []byte
	for _, entry := range []struct {
		field protowire.Number
		value uint64
	}{{2, in}, {3, out}, {4, write}, {5, read}, {9, thinking}} {
		if entry.value > 0 {
			usage = protowire.AppendVarint(protowire.AppendTag(usage, entry.field, protowire.VarintType), entry.value)
		}
	}
	model := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), []byte("ignored"))
	model = protowire.AppendBytes(protowire.AppendTag(model, 4, protowire.BytesType), usage)
	return protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), model)
}

func TestAntigravityGenerationUsage(t *testing.T) {
	ctx := context.Background()
	home := realDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	id := nativeUUID()
	start := generationCursor(ctx, id)
	db, err := sql.Open("sqlite", filepath.Join(dir, id+".db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY,data BLOB)"); err != nil {
		t.Fatal(err)
	}
	add := func(b []byte) {
		t.Helper()
		if _, err := db.Exec("INSERT INTO gen_metadata(data) VALUES(?)", b); err != nil {
			t.Fatal(err)
		}
	}
	add(generationFixture(38225, 5237, 0, 0, 4199))
	first := start.complete(ctx, nil)
	if first == nil || *first.InputTokens != 38225 || *first.OutputTokens != 5237 || *first.ThinkingTokens != 4199 {
		t.Fatal("first generation")
	}
	next := generationCursor(ctx, id)
	if next.usage(ctx) != nil {
		t.Fatal("recounted history")
	}
	add(generationFixture(6841, 1495, 38226, 0, 1109))
	second := next.complete(ctx, acpUsage(object{"inputTokens": json.Number("45067"), "outputTokens": json.Number("1495")}))
	if second == nil || *second.InputTokens != 45067 || *second.CacheReadTokens != 38226 || *second.OutputTokens != 1495 || *second.ThinkingTokens != 1109 {
		t.Fatal("cached continuation")
	}
	both := start.usage(ctx)
	if both == nil || *both.InputTokens != 83292 || *both.OutputTokens != 6732 || *both.ThinkingTokens != 5308 {
		t.Fatal("multiple generations")
	}
	add([]byte{0xff})
	if next.usage(ctx) != nil || generationCursor(ctx, "../"+id).path != "" {
		t.Fatal("accepted malformed or unscoped metadata")
	}
}
