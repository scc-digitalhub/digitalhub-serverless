// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package obs

import (
	"log/slog"
	"sync"
	"time"
)

// Names of the readiness gates, in the order they pass
// (docs/design/serverless-gateway.md, section 6.6.7).
const (
	GatePrepared    = "workload.prepared"
	GateStarted     = "workload.started"
	GateInitialized = "workload.initialized"
	GateWarm        = "workload.warm"
	GateListening   = "interfaces.listening"
)

// GateState is the state of a readiness gate.
type GateState string

const (
	// GateWaiting: an earlier gate has to pass first.
	GateWaiting GateState = "waiting"
	// GatePending: being worked on.
	GatePending GateState = "pending"
	// GatePassed and GateSkipped both let the gateway be ready.
	GatePassed  GateState = "passed"
	GateSkipped GateState = "skipped"
	// GateFailed: a gate that had passed does not hold any more.
	GateFailed GateState = "failed"
)

// Gates is the readiness of the gateway: it is ready when every gate has
// passed or was skipped, and it is not draining.
type Gates struct {
	logger *slog.Logger
	now    func() time.Time

	mu       sync.Mutex
	gates    []*gate
	started  bool // all gates passed at least once
	draining bool
	dead     string // why the gateway is not live, empty when it is
	// firstPass is told how long each gate was pending, the first time it
	// passes
	firstPass func(gate string, took time.Duration)
}

type gate struct {
	name   string
	state  GateState
	detail string
	since  time.Time     // when the gate entered its state
	took   time.Duration // how long it was pending before it passed
	passed bool          // it has passed once
}

// GateStatus is a gate as the health endpoint reports it.
type GateStatus struct {
	Name   string    `json:"name"`
	State  GateState `json:"state"`
	Detail string    `json:"detail,omitempty"`
	// After is how long the gate took to pass; For is how long it has been in
	// a state that is not final.
	After string `json:"after,omitempty"`
	For   string `json:"for,omitempty"`
}

// Status is the body of the health endpoints.
type Status struct {
	Ready bool         `json:"ready"`
	Phase string       `json:"phase"`
	Gates []GateStatus `json:"gates"`
}

// NewGates returns the gates of section 6.6.7, all waiting.
func NewGates(logger *slog.Logger) *Gates {
	g := &Gates{logger: logger, now: time.Now}
	for _, name := range []string{GatePrepared, GateStarted, GateInitialized, GateWarm, GateListening} {
		g.gates = append(g.gates, &gate{name: name, state: GateWaiting, since: g.now()})
	}
	return g
}

// Set changes the state of a gate. A change of state is logged; a change of
// detail only is not.
func (g *Gates) Set(name string, state GateState, detail string) {
	g.mu.Lock()
	tell := func() {}
	defer func() {
		g.mu.Unlock()
		tell() // not under the lock, which the metrics take to read the gates
	}()
	for _, current := range g.gates {
		if current.name != name {
			continue
		}
		if current.state == state {
			current.detail = detail
			return
		}
		now := g.now()
		elapsed := now.Sub(current.since)
		previous := current.state
		if state == GatePassed && previous == GatePending {
			current.took = elapsed
			if told := g.firstPass; told != nil && !current.passed {
				tell = func() { told(name, elapsed) }
			}
		}
		if state == GatePassed {
			current.passed = true
		}
		current.state, current.detail, current.since = state, detail, now
		if g.logger != nil {
			attributes := []any{"gate", name, "state", string(state)}
			if detail != "" {
				attributes = append(attributes, "detail", detail)
			}
			if previous == GatePending {
				attributes = append(attributes, "after", elapsed.Round(time.Millisecond).String())
			}
			g.logger.Info("readiness gate", attributes...)
		}
		if g.allPassed() {
			g.started = true
		}
		return
	}
}

// onFirstPass sets what is told how long each gate was pending, the first
// time it passes.
func (g *Gates) onFirstPass(told func(gate string, took time.Duration)) {
	g.mu.Lock()
	g.firstPass = told
	g.mu.Unlock()
}

func (g *Gates) allPassed() bool {
	for _, current := range g.gates {
		if current.state != GatePassed && current.state != GateSkipped {
			return false
		}
	}
	return true
}

// Drain makes the gateway not ready for good: it is shutting down.
func (g *Gates) Drain() {
	g.mu.Lock()
	g.draining = true
	g.mu.Unlock()
}

// Kill marks the gateway as not live, with the reason.
func (g *Gates) Kill(reason string) {
	g.mu.Lock()
	g.dead = reason
	g.mu.Unlock()
}

// Ready reports whether every gate passes and the gateway is not draining.
func (g *Gates) Ready() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.allPassed() && !g.draining
}

// Started reports whether the gateway has been ready at least once.
func (g *Gates) Started() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.started
}

// Live reports whether the gateway should be kept running.
func (g *Gates) Live() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dead == ""
}

// Status returns the state of every gate.
func (g *Gates) Status() Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	status := Status{Ready: g.allPassed() && !g.draining}
	switch {
	case g.dead != "":
		status.Phase = "failed: " + g.dead
	case g.draining:
		status.Phase = "draining"
	case status.Ready:
		status.Phase = "ready"
	case g.started:
		status.Phase = "not ready"
	default:
		status.Phase = "starting"
	}
	now := g.now()
	for _, current := range g.gates {
		entry := GateStatus{Name: current.name, State: current.state, Detail: current.detail}
		switch current.state {
		case GatePassed:
			if current.took > 0 {
				entry.After = current.took.Round(time.Millisecond).String()
			}
		case GatePending, GateFailed:
			entry.For = now.Sub(current.since).Round(time.Millisecond).String()
		}
		status.Gates = append(status.Gates, entry)
	}
	return status
}
