// What the agent makes of `docker events`: a short list of things worth
// keeping (a container ran out of memory, crashed, became unhealthy...), sent
// to the controller's journal, and the one thing the agent does about them on
// its own, restarting a container that opted in to being healed.
//
// This lives for the whole process, not for one tunnel connection: an
// auto-heal that stopped whenever the tunnel dropped would fail exactly when
// the controller is unreachable. While the tunnel is down the events wait in a
// bounded queue and are delivered on reconnection. Cf. ARCHITECTURE.md,
// "Journal des événements Docker, alertes étendues et auto-heal".
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Event kinds sent to the controller.
const (
	eventOOM        = "oom"          // the kernel killed the container for lack of memory
	eventCrashed    = "crashed"      // died with a non-zero code, nobody asked it to stop
	eventExited     = "exited"       // died with code 0, nobody asked it to stop (a finished job)
	eventStopped    = "stopped"      // died after a kill: docker stop, compose down, a redeploy
	eventStarted    = "started"      // started
	eventUnhealthy  = "unhealthy"    // its HEALTHCHECK started failing
	eventHealthy    = "healthy"      // its HEALTHCHECK passes again
	eventHealed     = "healed"       // the agent restarted it because it was unhealthy
	eventHealFailed = "heal_failed"  // the agent tried to restart it and docker refused
	eventGaveUp     = "heal_gave_up" // restarted too often already, the agent stops trying
)

// containerEvent is what the tunnel carries, one per thing that happened.
type containerEvent struct {
	TimeNano int64  `json:"time_nano"` // when it happened, nanoseconds since the epoch, as docker reports it
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Image    string `json:"image,omitempty"`
	StackID  string `json:"stack_id,omitempty"`
	Service  string `json:"service,omitempty"`
	Detail   string `json:"detail,omitempty"` // "exit 137", "3 restarts in 30 minutes"...
}

const (
	// killWindow: a die this soon after a kill on the same container is a requested stop.
	killWindow = 10 * time.Second
	// healReplayLimit: an unhealthy event older than this was replayed after a
	// restart of the events stream; whatever it said is no longer news.
	healReplayLimit = 2 * time.Minute
	// healWindow is the period over which wharf.heal.max restarts are counted.
	healWindow = 30 * time.Minute
	// defaultHealMax is wharf.heal.max when the label is absent or unreadable.
	defaultHealMax = 3
	// queueLimit bounds what waits for a tunnel that is down; the oldest are dropped.
	queueLimit = 1000
)

// rawEvent is one line of `docker events --format '{{json .}}'`.
type rawEvent struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
	Time     int64 `json:"time"`
	TimeNano int64 `json:"timeNano"`
}

func (r rawEvent) nanos() int64 {
	if r.TimeNano != 0 {
		return r.TimeNano
	}
	return r.Time * int64(time.Second)
}

// healPolicy is what a container's own labels ask for.
type healPolicy struct {
	Restart bool
	Max     int
}

// parseHealPolicy reads wharf.heal and wharf.heal.max from a container's labels.
// Anything that is not "restart" means no healing; an unreadable max is the default.
func parseHealPolicy(labels map[string]string) healPolicy {
	p := healPolicy{Max: defaultHealMax}
	if strings.EqualFold(strings.TrimSpace(labels["wharf.heal"]), "restart") {
		p.Restart = true
	}
	if raw := strings.TrimSpace(labels["wharf.heal.max"]); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 100 {
			p.Max = n
		}
	}
	return p
}

// eventClassifier turns docker's raw events into the few kinds worth keeping.
// Single goroutine: no locking.
type eventClassifier struct {
	kills map[string]int64 // container id -> time of its last kill
	ooms  map[string]int64 // container id -> time of its last oom
}

func newEventClassifier() *eventClassifier {
	return &eventClassifier{kills: map[string]int64{}, ooms: map[string]int64{}}
}

// classify returns the event to keep, if any. "kill" and the die that follows
// an "oom" produce nothing themselves: the first only marks the next die as a
// requested stop, the second would count one failure twice.
func (c *eventClassifier) classify(r rawEvent) (containerEvent, bool) {
	if r.Type != "container" || r.Actor.ID == "" {
		return containerEvent{}, false
	}
	now := r.nanos()
	attrs := r.Actor.Attributes
	ev := containerEvent{
		TimeNano: now,
		ID:       r.Actor.ID,
		Name:     attrs["name"],
		Image:    attrs["image"],
		StackID:  attrs["com.docker.compose.project"],
		Service:  attrs["com.docker.compose.service"],
	}
	id := r.Actor.ID
	switch action, _, _ := strings.Cut(r.Action, ":"); action {
	case "kill":
		c.remember(c.kills, id, now)
		return containerEvent{}, false
	case "oom":
		c.remember(c.ooms, id, now)
		ev.Kind = eventOOM
		return ev, true
	case "die":
		code := attrs["exitCode"]
		if t, ok := c.ooms[id]; ok && within(now, t, killWindow) {
			delete(c.ooms, id)
			delete(c.kills, id)
			return containerEvent{}, false
		}
		ev.Detail = "exit " + code
		if t, ok := c.kills[id]; ok && within(now, t, killWindow) {
			delete(c.kills, id)
			ev.Kind = eventStopped
			return ev, true
		}
		if code == "0" {
			ev.Kind = eventExited
		} else {
			ev.Kind = eventCrashed
		}
		return ev, true
	case "start":
		ev.Kind = eventStarted
		return ev, true
	case "health_status":
		switch strings.TrimSpace(strings.TrimPrefix(r.Action, "health_status:")) {
		case "unhealthy":
			ev.Kind = eventUnhealthy
			return ev, true
		case "healthy":
			ev.Kind = eventHealthy
			return ev, true
		}
	}
	return containerEvent{}, false
}

func within(now, then int64, d time.Duration) bool {
	delta := now - then
	return delta >= 0 && delta <= int64(d)
}

// remember records t for id and keeps the map from growing for ever: entries
// older than a minute can no longer matter.
func (c *eventClassifier) remember(m map[string]int64, id string, t int64) {
	m[id] = t
	if len(m) < 256 {
		return
	}
	for k, v := range m {
		if t-v > int64(time.Minute) {
			delete(m, k)
		}
	}
}

// healer restarts the unhealthy containers that asked for it, and gives up on
// one that keeps failing.
type healer struct {
	mu       sync.Mutex
	restarts map[string][]time.Time // container id -> when it was restarted, within healWindow
	gaveUp   map[string]bool
	busy     map[string]bool

	// Seams, replaced in tests.
	health  func(id string) string // docker's health status of the container, "" when it is gone
	restart func(id string) error
	emit    func(containerEvent)
	now     func() time.Time
}

func newHealer(emit func(containerEvent)) *healer {
	return &healer{
		restarts: map[string][]time.Time{},
		gaveUp:   map[string]bool{},
		busy:     map[string]bool{},
		health:   dockerHealth,
		restart:  dockerRestart,
		emit:     emit,
		now:      time.Now,
	}
}

// healthy forgets that the agent had given up on this container: it recovered
// by itself or by hand. Its restart history stays, so a container that is
// healed and fails again at once still reaches the limit.
func (h *healer) healthy(id string) {
	h.mu.Lock()
	delete(h.gaveUp, id)
	h.mu.Unlock()
}

// unhealthy handles one unhealthy event of a container whose labels ask for
// healing. It blocks for as long as docker restart takes: run it in its own goroutine.
func (h *healer) unhealthy(ev containerEvent, p healPolicy) {
	if !p.Restart {
		return
	}
	now := h.now()
	if age := now.Sub(time.Unix(0, ev.TimeNano)); age > healReplayLimit {
		return
	}

	h.mu.Lock()
	if h.busy[ev.ID] {
		h.mu.Unlock()
		return
	}
	h.busy[ev.ID] = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.busy, ev.ID)
		h.mu.Unlock()
	}()

	// A redeploy or a manual restart may have fixed it since the event.
	if h.health(ev.ID) != "unhealthy" {
		return
	}

	h.mu.Lock()
	recent := h.restarts[ev.ID][:0:0]
	for _, t := range h.restarts[ev.ID] {
		if now.Sub(t) < healWindow {
			recent = append(recent, t)
		}
	}
	h.restarts[ev.ID] = recent
	if len(recent) >= p.Max {
		already := h.gaveUp[ev.ID]
		h.gaveUp[ev.ID] = true
		h.mu.Unlock()
		if !already {
			out := ev
			out.Kind, out.TimeNano = eventGaveUp, now.UnixNano()
			out.Detail = fmt.Sprintf("%d restarts in the last %d minutes, still unhealthy", len(recent), int(healWindow.Minutes()))
			h.emit(out)
		}
		return
	}
	h.restarts[ev.ID] = append(recent, now)
	h.mu.Unlock()

	out := ev
	out.TimeNano = h.now().UnixNano()
	if err := h.restart(ev.ID); err != nil {
		out.Kind, out.Detail = eventHealFailed, truncateDetail(err.Error())
	} else {
		out.Kind, out.Detail = eventHealed, "restarted because it was unhealthy"
	}
	h.emit(out)
}

func truncateDetail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

func dockerHealth(id string) string {
	out, err := exec.Command("docker", "inspect", "--format", "{{if .State.Health}}{{.State.Health.Status}}{{end}}", id).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func dockerRestart(id string) error {
	if out, err := exec.Command("docker", "restart", id).CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// eventHub is the process-wide meeting point: the watcher puts events in, the
// tunnel (when there is one) takes them out.
type eventHub struct {
	mu      sync.Mutex
	queue   []containerEvent
	pending chan struct{} // signalled when the queue has something
	changed chan struct{} // signalled when docker's state changed, cf. tunnelOnce
}

func newEventHub() *eventHub {
	return &eventHub{pending: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
}

func (h *eventHub) push(ev containerEvent) {
	h.mu.Lock()
	h.queue = append(h.queue, ev)
	if over := len(h.queue) - queueLimit; over > 0 {
		h.queue = append([]containerEvent(nil), h.queue[over:]...)
	}
	h.mu.Unlock()
	h.kick()
}

// take removes and returns everything queued.
func (h *eventHub) take() []containerEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.queue
	h.queue = nil
	return out
}

// putBack returns events that could not be delivered, ahead of anything newer.
func (h *eventHub) putBack(evs []containerEvent) {
	if len(evs) == 0 {
		return
	}
	h.mu.Lock()
	h.queue = append(append([]containerEvent(nil), evs...), h.queue...)
	if over := len(h.queue) - queueLimit; over > 0 {
		h.queue = h.queue[over:]
	}
	h.mu.Unlock()
	h.kick()
}

// kick says there is something to send; a no-op when it already says so.
func (h *eventHub) kick() {
	select {
	case h.pending <- struct{}{}:
	default:
	}
}

func (h *eventHub) signalChanged() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

// hostEvents is the process-wide hub, started once by runHostStateTunnel.
var hostEvents = newEventHub()

// watchEvents streams `docker events` for as long as ctx lives, restarting the
// subprocess if it ends. Every line signals a state change; the container ones
// are classified, queued, and may trigger a heal. After a restart of the stream
// it asks for what it missed (--since the last event seen).
func watchEvents(ctx context.Context, hub *eventHub) {
	classifier := newEventClassifier()
	healer := newHealer(hub.push)
	var lastSeen int64
	for ctx.Err() == nil {
		args := []string{"events",
			"--filter", "type=container", "--filter", "type=image",
			"--filter", "type=volume", "--filter", "type=network", "--format", "{{json .}}"}
		if lastSeen != 0 {
			args = append(args, "--since", strconv.FormatInt(lastSeen/int64(time.Second), 10))
		}
		cmd := exec.CommandContext(ctx, "docker", args...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			log.Println("events: docker events pipe:", err)
			time.Sleep(3 * time.Second)
			continue
		}
		if err := cmd.Start(); err != nil {
			log.Println("events: docker events start:", err)
			time.Sleep(3 * time.Second)
			continue
		}

		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			hub.signalChanged()
			var raw rawEvent
			if err := json.Unmarshal(scanner.Bytes(), &raw); err != nil {
				continue
			}
			// --since is in whole seconds, so the last second comes back: skip
			// what was older than the last event seen (an event at exactly that
			// time may be replayed; the controller drops the duplicate).
			n := raw.nanos()
			if n != 0 && n < lastSeen {
				continue
			}
			if n > lastSeen {
				lastSeen = n
			}
			handleRawEvent(raw, classifier, healer, hub)
		}
		cmd.Wait()

		if ctx.Err() == nil {
			log.Println("events: docker events stream ended, restarting in 3s")
			time.Sleep(3 * time.Second)
		}
	}
}

// handleRawEvent classifies one event, queues it, and starts a heal if the
// container asked for one.
func handleRawEvent(raw rawEvent, c *eventClassifier, h *healer, hub *eventHub) {
	ev, ok := c.classify(raw)
	if !ok {
		return
	}
	hub.push(ev)
	switch ev.Kind {
	case eventHealthy:
		h.healthy(ev.ID)
	case eventUnhealthy:
		if p := parseHealPolicy(raw.Actor.Attributes); p.Restart {
			go h.unhealthy(ev, p)
		}
	}
}
