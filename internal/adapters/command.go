package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	bundled "github.com/Helms-AI/harness-router/adapters"
	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/service"
)

type Starter func(context.Context) (service.Runtime, error)

func contextURL(ctx context.Context, rt service.Runtime, name, cwd string) (string, error) {
	if !slug.MatchString(name) {
		return "", errors.New("invalid harness slug")
	}
	abs, e := filepath.Abs(cwd)
	if e != nil {
		return "", e
	}
	abs, e = filepath.EvalSymlinks(abs)
	if e != nil {
		return "", e
	}
	body, _ := json.Marshal(map[string]string{"cwd": abs, "harness": name})
	req, e := http.NewRequestWithContext(ctx, "POST", "http://127.0.0.1:"+strconv.Itoa(rt.Port)+"/_router/context", bytes.NewReader(body))
	if e != nil {
		return "", e
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+config.Token())
	cl := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := cl.Do(req)
	if e != nil {
		return "", e
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("register workspace: HTTP %d", resp.StatusCode)
	}
	var obj map[string]any
	if e = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&obj); e != nil {
		return "", e
	}
	for _, key := range []string{"id", "ctx_id", "context_id"} {
		if id, ok := obj[key].(string); ok && slug.MatchString(id) {
			return rt.URL + "/h/" + url.PathEscape(name) + "/w/" + url.PathEscape(id), nil
		}
	}
	return "", errors.New("registration returned no valid context ID")
}
func protocol(p string) string {
	switch p {
	case "openai", "completions", "openai-chat", "chat-completions":
		return "chat"
	case "openai-responses":
		return "responses"
	case "messages", "anthropic-messages":
		return "anthropic"
	case "google":
		return "gemini"
	}
	return p
}
func printEnv(ctx context.Context, args []string, ensure Starter, out io.Writer) error {
	if len(args) < 1 {
		return errors.New("usage: print-env <protocol> [--harness name] [--cwd directory]")
	}
	fs := flag.NewFlagSet("print-env", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("harness", "generic", "")
	cwd := fs.String("cwd", ".", "")
	if e := fs.Parse(args[1:]); e != nil {
		return e
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected print-env arguments")
	}
	p := protocol(args[0])
	switch p {
	case "anthropic", "chat", "responses", "gemini":
	default:
		return errors.New("protocol must be anthropic, chat, responses or gemini")
	}
	rt, e := ensure(ctx)
	if e != nil {
		return e
	}
	base, e := contextURL(ctx, rt, *name, *cwd)
	if e != nil {
		return e
	}
	env := map[string]string{"HARNESS_ROUTER_TOKEN": config.Token(), "HARNESS_ROUTER_BASE_URL": base}
	switch p {
	case "anthropic":
		env["ANTHROPIC_BASE_URL"] = base
		env["ANTHROPIC_AUTH_TOKEN"] = config.Token()
		env["ANTHROPIC_MODEL"] = "auto"
	case "gemini":
		env["GOOGLE_GEMINI_BASE_URL"] = base
		env["GEMINI_API_KEY"] = config.Token()
		env["GOOGLE_API_KEY"] = config.Token()
	default:
		env["OPENAI_BASE_URL"] = base + "/v1"
		env["OPENAI_API_KEY"] = config.Token()
	}
	for _, k := range sortedKeys(env) {
		if runtime.GOOS == "windows" {
			fmt.Fprintf(out, "$env:%s = '%s'\n", k, strings.ReplaceAll(env[k], "'", "''"))
		} else {
			fmt.Fprintf(out, "export %s=%s\n", k, shQuote(env[k]))
		}
	}
	return nil
}
func run(ctx context.Context, m Manifest, home string, rt service.Runtime, args []string, out io.Writer) error {
	bin, e := m.executable()
	if e != nil {
		return e
	}
	cwd, e := os.Getwd()
	if e != nil {
		return e
	}
	contextBase, e := contextURL(ctx, rt, m.Name, cwd)
	if e != nil {
		return e
	}
	extension := ""
	for _, arg := range m.Run.Args {
		if strings.Contains(arg, "{{pi_extension}}") {
			dir, e := os.MkdirTemp(home, "pi-launch-")
			if e != nil {
				return e
			}
			defer os.RemoveAll(dir)
			extension = filepath.Join(dir, "provider.mjs")
			data, e := bundled.Files.ReadFile("pi-provider.mjs")
			if e != nil {
				return e
			}
			if e = config.Atomic(extension, data, 0600); e != nil {
				return e
			}
			break
		}
	}
	if m.Workspace == "header" {
		contextBase = rt.URL + "/h/" + m.Name
	}
	expand := strings.NewReplacer("{{base_url}}", rt.URL+"/h/"+m.Name, "{{context_url}}", contextBase, "{{cwd}}", cwd, "{{home}}", home, "{{harness}}", m.Name, "{{pi_extension}}", extension, "{{token}}", config.Token())
	launch := make([]string, 0, len(m.Run.Args)+len(args))
	for _, v := range m.Run.Args {
		if strings.Contains(v, "{{token}}") {
			return errors.New("adapter tokens belong in environment variables")
		}
		launch = append(launch, expand.Replace(v))
	}
	launch = append(launch, args...)
	cmd := exec.CommandContext(ctx, bin, launch...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = out
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), wrappedHook+"=1", wrappedHook+"_HARNESS="+m.Name)
	for k, v := range m.Run.Env {
		cmd.Env = append(cmd.Env, k+"="+expand.Replace(v))
	}
	return cmd.Run()
}
func Doctor(ctx context.Context, home string) error {
	manifests, e := Load(home)
	if e != nil {
		return e
	}
	entries, e := os.ReadDir(filepath.Join(home, "attachments"))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	var problems []error
	for _, v := range entries {
		if !v.IsDir() {
			continue
		}
		s, e := readState(home, v.Name())
		if os.IsNotExist(e) {
			continue
		}
		if e == nil {
			if _, ok := manifests[v.Name()]; !ok {
				e = errors.New("manifest unavailable")
			} else {
				e = checkState(s)
			}
		}
		if e != nil {
			problems = append(problems, fmt.Errorf("%s: %w", v.Name(), e))
		}
	}
	return errors.Join(problems...)
}
func Command(ctx context.Context, args []string, home string, ensure Starter, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("missing adapter command")
	}
	verb := args[0]
	tierFirst := false
	if verb == "print-env" || verb == "run" || verb == "attach" {
		var cfg config.Store
		if err := cfg.Reload(home); err == nil {
			tierFirst = cfg.Load().TierFirst()
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if verb == "print-env" {
		if !tierFirst {
			return errors.New("provider-first uses the native harness session; run harness-router run <name> -- [args], or explicitly configure routing_mode: tier_first for gateway clients")
		}
		return printEnv(ctx, args[1:], ensure, out)
	}
	manifests, e := Load(home)
	if e != nil {
		return e
	}
	if verb == "detect" {
		for _, name := range ordered(manifests) {
			m := manifests[name]
			bin, err := m.executable()
			if err != nil {
				continue
			}
			p, e := m.path()
			if e != nil {
				return e
			}
			fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", name, m.Protocol, bin, p)
		}
		return nil
	}
	if verb == "doctor" {
		return Doctor(ctx, home)
	}
	if len(args) < 2 {
		return fmt.Errorf("%s requires a harness name", verb)
	}
	name := args[1]
	m, found := manifests[name]
	if !found && !(name == "all" && verb == "attach") && !(slug.MatchString(name) && verb == "detach") {
		return fmt.Errorf("unknown adapter %q", name)
	}
	if verb == "run" {
		if len(args) > 2 && args[2] != "--" {
			return errors.New("usage: run <name> -- [harness arguments]")
		}
		pass := []string{}
		if len(args) > 2 {
			pass = args[3:]
		}
		if !tierFirst {
			return nativeRun(ctx, m, home, pass, out)
		}
		rt, e := ensure(ctx)
		if e != nil {
			return e
		}
		return run(ctx, m, home, rt, pass, out)
	}
	if len(args) != 2 {
		return errors.New("unexpected arguments")
	}
	if verb != "attach" && verb != "detach" {
		return fmt.Errorf("unknown adapter command %q", verb)
	}
	if e = os.MkdirAll(home, 0700); e != nil {
		return e
	}
	if verb == "detach" {
		return service.WithFileLock(ctx, filepath.Join(home, "adapters.lock"), func() error {
			e := detach(home, name)
			if e == nil {
				fmt.Fprintln(out, "Detached", name)
			}
			return e
		})
	}
	var rt service.Runtime
	if tierFirst {
		rt, e = ensure(ctx)
		if e != nil {
			return e
		}
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	names := []string{name}
	if name == "all" {
		names = ordered(manifests)
	}
	sort.Strings(names)
	return service.WithFileLock(ctx, filepath.Join(home, "adapters.lock"), func() error {
		for _, n := range names {
			a := manifests[n]
			if _, e := a.executable(); e != nil {
				if name == "all" {
					continue
				}
				return e
			}
			if !tierFirst {
				if !supportsNative(n) {
					if name == "all" {
						fmt.Fprintf(out, "Skipped %s: no blocking native hook; use harness-router native-turn --harness %s\n", n, n)
						continue
					}
					return unsupportedNative(n)
				}
				a.Strategy = "wrapper"
				a.Attach.Wrapper = true
			}
			if e := attach(a, home, exe, rt.AdapterURL()+"/h/"+n); e != nil {
				return fmt.Errorf("attach %s: %w", n, e)
			}
			fmt.Fprintf(out, "Attached %s; run with harness-router run %s -- [args]\n", n, n)
		}
		return nil
	})
}
