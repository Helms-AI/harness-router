package sessions

import (
	"context"
	"database/sql"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protowire"
)

// Antigravity CLI 1.5 stores generation metrics alongside the native session.
// Only look at new rows in this conversation, never scan other conversations.
// Missing, busy or unrecognized storage must not fail a successful turn.
type generationSnapshot struct {
	path  string
	index int64
	file  os.FileInfo
}

func generationCursor(ctx context.Context, id string) generationSnapshot {
	home, err := os.UserHomeDir()
	key, parseErr := uuid.Parse(id)
	if err != nil || parseErr != nil || key.String() != id {
		return generationSnapshot{}
	}
	path := filepath.Join(home, ".gemini", "antigravity-cli", "conversations", id+".db")
	s := generationSnapshot{path: path, index: -1}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return s
	}
	if err != nil {
		return generationSnapshot{}
	}
	s.file = info
	db := s.open()
	if db == nil {
		return generationSnapshot{}
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if db.QueryRowContext(ctx, "SELECT coalesce(max(idx),-1) FROM gen_metadata").Scan(&s.index) != nil {
		return generationSnapshot{}
	}
	return s
}

func (s generationSnapshot) open() *sql.DB {
	if s.path == "" {
		return nil
	}
	path, err := filepath.EvalSymlinks(s.path)
	if err != nil || path != s.path {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || s.file != nil && !os.SameFile(s.file, info) {
		return nil
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_pragma=trusted_schema(0)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil
	}
	return db
}

func (s generationSnapshot) usage(ctx context.Context) *Usage {
	db := s.open()
	if db == nil {
		return nil
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	rows, err := db.QueryContext(ctx, "SELECT CASE WHEN length(data)<=8388608 THEN data END FROM gen_metadata WHERE idx>? ORDER BY idx LIMIT 65", s.index)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var counts generationCounts
	n := 0
	for rows.Next() {
		var data []byte
		if n >= 64 || rows.Scan(&data) != nil || !counts.add(data) {
			return nil
		}
		n++
	}
	if rows.Err() != nil || n == 0 {
		return nil
	}
	return counts.usage()
}

// Field numbers follow CortexStepGeneratorMetadata.chat_model (1),
// ChatModelMetadata.usage (4), and ModelUsageStats. Skip all other payloads
// without decoding or retaining their contents.
func messageField(b []byte, field protowire.Number) []byte {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeField(b)
		if n < 0 {
			return nil
		}
		if num == field && typ == protowire.BytesType {
			_, _, size := protowire.ConsumeTag(b)
			body, _ := protowire.ConsumeBytes(b[size:n])
			return body
		}
		b = b[n:]
	}
	return nil
}

type generationCounts struct {
	input, output, write, read, thinking int64
	hasThinking                          bool
}

func (g *generationCounts) add(data []byte) bool {
	b := messageField(messageField(data, 1), 4)
	var seen uint16
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeField(b)
		if n < 0 {
			return false
		}
		var dst *int64
		switch num {
		case 2:
			dst = &g.input
		case 3:
			dst = &g.output
		case 4:
			dst = &g.write
		case 5:
			dst = &g.read
		case 9:
			dst = &g.thinking
			g.hasThinking = true
		default:
			b = b[n:]
			continue
		}
		if typ != protowire.VarintType || seen&(1<<num) != 0 {
			return false
		}
		seen |= 1 << num
		_, _, size := protowire.ConsumeTag(b)
		v, k := protowire.ConsumeVarint(b[size:n])
		if k < 0 || v > uint64(math.MaxInt64-*dst) {
			return false
		}
		*dst += int64(v)
		b = b[n:]
	}
	return seen&(1<<3) != 0 && seen&((1<<2)|(1<<4)|(1<<5)) != 0
}

func (g generationCounts) usage() *Usage {
	in := sumTokens(&g.input, &g.read, &g.write)
	if in == nil || g.thinking > g.output {
		return nil
	}
	u := &Usage{InputTokens: in, OutputTokens: &g.output, CacheReadTokens: &g.read, CacheWriteTokens: &g.write}
	if g.hasThinking {
		u.ThinkingTokens = &g.thinking
	}
	return u
}

// Never add the same generation twice. Only fill gaps when totals agree.
func (s generationSnapshot) complete(ctx context.Context, reported *Usage) *Usage {
	if reported != nil && reported.CacheReadTokens != nil && reported.CacheWriteTokens != nil && reported.ThinkingTokens != nil {
		return reported
	}
	local := s.usage(ctx)
	if reported == nil {
		return local
	}
	if local == nil || *reported.InputTokens != *local.InputTokens || *reported.OutputTokens != *local.OutputTokens {
		return reported
	}
	if reported.CacheReadTokens == nil {
		reported.CacheReadTokens = local.CacheReadTokens
	}
	if reported.CacheWriteTokens == nil {
		reported.CacheWriteTokens = local.CacheWriteTokens
	}
	if reported.ThinkingTokens == nil {
		reported.ThinkingTokens = local.ThinkingTokens
	}
	return reported
}
