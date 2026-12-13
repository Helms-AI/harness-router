package media

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	bundle "github.com/Helms-AI/harness-router"
)

//go:embed warm_protocol.py
var warmProtocol string

type workerHeader struct {
	Version   int     `json:"v"`
	Length    int     `json:"length"`
	Seconds   float64 `json:"seconds"`
	PeakBytes uint64  `json:"peak_bytes"`
}
type warmProcess struct {
	workspace string
	id        string
	cmd       *exec.Cmd
	in        io.WriteCloser
	out       *bufio.Reader
}
type warmWorkers struct {
	start      func(Request) (*warmProcess, error)
	mu         sync.Mutex
	proc       *warmProcess
	timer      *time.Timer
	active     atomic.Bool
	idle       time.Duration
	last       workerHeader
	generation uint64
	starts     int
}

func (p *warmProcess) exchange(ctx context.Context, r Request, out io.Writer) (workerHeader, error) {
	// Interrupt blocked pipe I/O and native GPU calls when this turn is canceled.
	stop := context.AfterFunc(ctx, func() { _ = p.cmd.Process.Kill() })
	defer stop()
	if err := json.NewEncoder(p.in).Encode(map[string]any{"prompt": r.Prompt, "size": r.Size, "seed": r.Seed}); err != nil {
		return workerHeader{}, err
	}
	header, err := p.out.ReadSlice('\n')
	if err != nil {
		return workerHeader{}, err
	}
	var h workerHeader
	if len(header) > 1024 || json.Unmarshal(header, &h) != nil || h.Version != 1 || h.Length < 1 || h.Length > maxPNG {
		return workerHeader{}, ErrInvalid
	}
	payload := make([]byte, h.Length)
	if _, err = io.ReadFull(p.out, payload); err != nil {
		return workerHeader{}, err
	}
	if ctx.Err() != nil {
		return h, ctx.Err()
	}
	_, err = out.Write(payload)
	return h, err
}
func (p *warmProcess) stop() {
	p.in.Close()
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
}
func (w *warmWorkers) stopLocked() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if w.proc != nil {
		w.proc.stop()
		w.proc = nil
	}
	w.active.Store(false)
}
func (w *warmWorkers) close() { w.mu.Lock(); defer w.mu.Unlock(); w.stopLocked() }

func (m *Manager) newProcess(r Request) (*warmProcess, error) {
	cmd, err := m.command(context.Background(), r)
	if err != nil {
		return nil, err
	}
	layout := localWorkers[r.Model]
	source, err := bundle.Portable.ReadFile("scripts/" + layout.name + "-worker.py")
	if err != nil {
		return nil, err
	}
	// Bind __file__ to the already-authorized installed worker snapshot. Using
	// compiled-in driver code gives existing installations the current protocol.
	file := cmd.Args[len(cmd.Args)-1]
	cmd.Args = append(cmd.Args[:len(cmd.Args)-1], "-c", warmProtocol, string(source), file)
	cmd.Stdin = nil
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	return &warmProcess{id: r.Model, cmd: cmd, in: in, out: bufio.NewReaderSize(out, 2048)}, nil
}
func (m *Manager) renderWarm(ctx context.Context, r Request, out io.Writer) error {
	w := &m.pool
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if w.proc != nil && (w.proc.id != r.Model || w.proc.workspace != r.workspace) {
		w.stopLocked()
	}
	reused := w.proc != nil
	for {
		if w.proc == nil {
			start := w.start
			if start == nil {
				start = m.newProcess
			}
			p, err := start(r)
			if err != nil {
				return err
			}
			p.workspace = r.workspace
			w.proc = p
			w.active.Store(true)
			w.starts++
		}
		p := w.proc
		h, err := p.exchange(ctx, r, out)
		if err != nil {
			w.stopLocked()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if reused {
				reused = false
				continue
			}
			return errors.New("local worker failed before publication")
		}
		w.last = h
		w.generation++
		generation := w.generation
		idle := w.idle
		if idle == 0 {
			idle = 45 * time.Second
		}
		w.timer = time.AfterFunc(idle, func() {
			w.mu.Lock()
			if w.proc != p || w.timer == nil || w.generation != generation {
				w.mu.Unlock()
				return
			}
			w.stopLocked()
			w.mu.Unlock()
			m.mu.Lock()
			if !m.active && !w.active.Load() {
				m.releaseLock()
			}
			m.mu.Unlock()
		})
		return nil
	}
}
