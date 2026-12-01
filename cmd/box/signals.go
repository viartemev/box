package main

import (
	"fmt"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
)

// signalGuard keeps SIGINT, SIGTERM and SIGHUP from killing box in the middle
// of a session. Killed at once, box left the sandbox behind with its disk, a
// rules proxy and a journal start without an end; a
// closed terminal window (SIGHUP) did that too. What a signal does depends on
// where the session is:
//   - before the VM boots, nothing would end by itself: the registered undo
//     steps run (the proxy) and box exits with 128+signal;
//   - while msb runs, msb gets the signal and the session ends the usual way.
//     Only SIGTERM and SIGHUP are passed on: Ctrl-C in the terminal reaches
//     msb's process group by itself, and a second SIGINT would be one too many;
//   - after msb exits, box is already cleaning up and lets that finish.
type signalGuard struct {
	ch   chan os.Signal
	mu   sync.Mutex
	undo []undoStep
	next int
	proc *os.Process // msb while it runs
	// booted: the VM of the current launch was started; undo no longer applies.
	booted bool
	exit   func(int) // os.Exit; tests replace it
}

type undoStep struct {
	id int
	fn func()
}

func guardSignals() *signalGuard {
	g := &signalGuard{ch: make(chan os.Signal, 4), exit: os.Exit}
	signal.Notify(g.ch, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for sig := range g.ch {
			g.handle(sig)
		}
	}()
	return g
}

func (g *signalGuard) stop() {
	signal.Stop(g.ch)
	close(g.ch)
}

func (g *signalGuard) handle(sig os.Signal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.proc != nil:
		if sig != os.Interrupt {
			_ = g.proc.Signal(sig)
		}
	case !g.booted:
		fmt.Fprintf(os.Stderr, "\nbox: %s: %v, убираю за сессией\n", errInterrupted, sig)
		for i := len(g.undo) - 1; i >= 0; i-- {
			g.undo[i].fn()
		}
		code := 1
		if s, ok := sig.(syscall.Signal); ok {
			code = 128 + int(s)
		}
		g.exit(code)
	}
}

// onAbort registers what to undo if a signal ends the session before its VM
// boots; the returned function drops the step once it is no longer needed.
func (g *signalGuard) onAbort(fn func()) (forget func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next++
	id := g.next
	g.undo = append(g.undo, undoStep{id, fn})
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.undo = slices.DeleteFunc(g.undo, func(u undoStep) bool { return u.id == id })
	}
}

// boot starts the VM with signals held off, so that one lands either before
// (undo, nothing runs yet) or after (msb gets it), never in between with a VM
// nobody would remove. start returns msb's process.
func (g *signalGuard) boot(start func() (*os.Process, error)) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, err := start()
	if err != nil {
		return err
	}
	g.proc, g.booted = p, true
	return nil
}

// exited: msb is gone, signals no longer go to it.
func (g *signalGuard) exited() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.proc = nil
}
