package sessions

import "math"

// Input includes cache reads and writes. Output includes thinking. Breakdowns
// are subsets, never extra tokens. A nil counter means it was not reported.
func zeroUsage() *Usage {
	return &Usage{
		InputTokens:      new(int64),
		OutputTokens:     new(int64),
		CacheReadTokens:  new(int64),
		CacheWriteTokens: new(int64),
		ThinkingTokens:   new(int64),
	}
}

func sumTokens(base *int64, extras ...*int64) *int64 {
	if base == nil {
		return nil
	}
	total := *base
	for _, n := range extras {
		if n != nil {
			if *n > math.MaxInt64-total {
				return nil
			}
			total += *n
		}
	}
	return &total
}

func claudeUsage(v object) *Usage {
	u := &Usage{
		CacheReadTokens:  num(v, "cache_read_input_tokens"),
		CacheWriteTokens: num(v, "cache_creation_input_tokens"),
		OutputTokens:     num(v, "output_tokens"),
		ThinkingTokens:   num(v, "thinking_tokens"),
	}
	u.InputTokens = sumTokens(num(v, "input_tokens"), u.CacheReadTokens, u.CacheWriteTokens)
	if u.ThinkingTokens != nil && (u.OutputTokens == nil || *u.ThinkingTokens > *u.OutputTokens) {
		u.ThinkingTokens = nil
	}
	if u.InputTokens == nil && u.OutputTokens == nil {
		return nil
	}
	return u
}

func codexUsage(v object) *Usage {
	u := &Usage{
		InputTokens:     num(v, "inputTokens"),
		OutputTokens:    num(v, "outputTokens"),
		CacheReadTokens: num(v, "cachedInputTokens"),
		ThinkingTokens:  num(v, "reasoningOutputTokens"),
	}
	if u.InputTokens == nil || u.OutputTokens == nil {
		return nil
	}
	return u
}

// ACP prompt results report session totals. Context-window usage_update
// events measure occupancy and must never be treated as per-turn usage.
func acpUsage(v object) *Usage {
	u := &Usage{
		InputTokens:      num(v, "inputTokens"),
		OutputTokens:     num(v, "outputTokens"),
		CacheReadTokens:  num(v, "cachedReadTokens"),
		CacheWriteTokens: num(v, "cachedWriteTokens"),
		ThinkingTokens:   num(v, "thoughtTokens"),
	}
	if u.InputTokens == nil || u.OutputTokens == nil {
		return nil
	}
	return u
}

func difference(now, prev *int64) *int64 {
	if now == nil || prev == nil || *now < *prev {
		return nil
	}
	d := *now - *prev
	return &d
}

func usageDelta(now, prev *Usage) *Usage {
	if now == nil || prev == nil {
		return nil
	}
	u := &Usage{
		InputTokens:      difference(now.InputTokens, prev.InputTokens),
		OutputTokens:     difference(now.OutputTokens, prev.OutputTokens),
		CacheReadTokens:  difference(now.CacheReadTokens, prev.CacheReadTokens),
		CacheWriteTokens: difference(now.CacheWriteTokens, prev.CacheWriteTokens),
		ThinkingTokens:   difference(now.ThinkingTokens, prev.ThinkingTokens),
	}
	if u.InputTokens == nil || u.OutputTokens == nil {
		return nil
	}
	if cached := sumTokens(new(int64), u.CacheReadTokens, u.CacheWriteTokens); cached == nil || *cached > *u.InputTokens {
		u.CacheReadTokens = nil
		u.CacheWriteTokens = nil
	}
	if u.ThinkingTokens != nil && *u.ThinkingTokens > *u.OutputTokens {
		u.ThinkingTokens = nil
	}
	return u
}
