package ingress

import (
	"context"
	"errors"
	"net/url"
	"strconv"

	"github.com/Helms-AI/harness-router/internal/media"
	"github.com/Helms-AI/harness-router/internal/operation"
	"github.com/Helms-AI/harness-router/internal/telemetry"
)

func (s *Server) observation(ctx context.Context, cwd string, q operation.Call) (any, error) {
	if q.Command == "stats" {
		var args struct {
			Since, Until, Harness, Stage, Tier, After string
			Status                                    *int
			Limit                                     int
		}
		if err := operation.Decode(q.Arguments, &args); err != nil {
			return nil, err
		}
		values := url.Values{"since": {args.Since}, "until": {args.Until}, "harness": {args.Harness}, "stage": {args.Stage}, "tier": {args.Tier}}
		if args.Status != nil {
			values.Set("status", strconv.Itoa(*args.Status))
		}
		f, err := telemetry.ParseFilter(values)
		if err != nil {
			return nil, err
		}
		f.Root, f.Exact = cwd, true
		if q.Action == "traces" {
			return s.Log.Page(ctx, f, args.After, args.Limit)
		}
		if args.After != "" || args.Limit != 0 {
			return nil, errors.New("pagination is available for traces")
		}
		return s.Log.Summary(ctx, f)
	}
	var a struct {
		ID, Key, Prompt, After string
		Limit                  int
	}
	// The CLI and MCP allow the page size to be omitted, as the dashboard does.
	a.Limit = 50
	if err := operation.Decode(q.Arguments, &a); err != nil {
		return nil, err
	}
	switch q.Action {
	case "list":
		return s.Media.Page(cwd, a.After, a.Limit)
	case "get":
		return s.Media.Get(cwd, a.ID)
	case "cancel":
		return s.Media.Cancel(cwd, a.ID)
	case "retry":
		return s.Media.Retry(cwd, a.ID, a.Key, a.Prompt)
	}
	return nil, media.ErrInvalid
}
