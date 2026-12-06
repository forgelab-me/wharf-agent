package main

import (
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"
)

// line builds one docker events line the way `--format '{{json .}}'` prints it.
func line(t *testing.T, action, id string, at time.Time, attrs map[string]string) rawEvent {
	t.Helper()
	if attrs == nil {
		attrs = map[string]string{}
	}
	if _, ok := attrs["name"]; !ok {
		attrs["name"] = "web-1"
	}
	doc := map[string]any{
		"Type": "container", "Action": action,
		"Actor": map[string]any{"ID": id, "Attributes": attrs},
		"time":  at.Unix(), "timeNano": at.UnixNano(),
	}
	raw, _ := json.Marshal(doc)
	var r rawEvent
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func kinds(evs []containerEvent) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Kind)
	}
	return out
}

func classifyAll(t *testing.T, c *eventClassifier, raws ...rawEvent) []containerEvent {
	t.Helper()
	var out []containerEvent
	for _, r := range raws {
		if ev, ok := c.classify(r); ok {
			out = append(out, ev)
		}
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestClassifyRequestedStopIsNotACrash(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	c := newEventClassifier()
	// what docker stop emits: kill, die, stop
	got := classifyAll(t, c,
		line(t, "kill", "abc", base, map[string]string{"signal": "15"}),
		line(t, "die", "abc", base.Add(2*time.Second), map[string]string{"exitCode": "143"}),
		line(t, "stop", "abc", base.Add(2*time.Second), nil),
	)
	if !equal(kinds(got), []string{eventStopped}) {
		t.Fatalf("kinds = %v, want [stopped]", kinds(got))
	}
	if got[0].Detail != "exit 143" || got[0].Name != "web-1" {
		t.Fatalf("event = %+v", got[0])
	}
}

func TestClassifyCrashAndFinishedJob(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	c := newEventClassifier()
	got := classifyAll(t, c,
		line(t, "die", "abc", base, map[string]string{"exitCode": "1"}),
		line(t, "die", "job", base, map[string]string{"exitCode": "0"}),
	)
	if !equal(kinds(got), []string{eventCrashed, eventExited}) {
		t.Fatalf("kinds = %v", kinds(got))
	}
}

func TestClassifyOOMCountsOnce(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	c := newEventClassifier()
	got := classifyAll(t, c,
		line(t, "oom", "abc", base, nil),
		line(t, "die", "abc", base, map[string]string{"exitCode": "137"}),
	)
	if !equal(kinds(got), []string{eventOOM}) {
		t.Fatalf("kinds = %v, want [oom] (the die that follows is the same failure)", kinds(got))
	}
	// a later, unrelated crash of the same container still counts
	later := classifyAll(t, c, line(t, "die", "abc", base.Add(time.Minute), map[string]string{"exitCode": "1"}))
	if !equal(kinds(later), []string{eventCrashed}) {
		t.Fatalf("later kinds = %v", kinds(later))
	}
}

func TestClassifyAKillLongAgoDoesNotExcuseACrash(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	c := newEventClassifier()
	got := classifyAll(t, c,
		line(t, "kill", "abc", base, nil),
		line(t, "die", "abc", base.Add(time.Minute), map[string]string{"exitCode": "1"}),
	)
	if !equal(kinds(got), []string{eventCrashed}) {
		t.Fatalf("kinds = %v", kinds(got))
	}
}

func TestClassifyHealthAndStart(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	c := newEventClassifier()
	got := classifyAll(t, c,
		line(t, "start", "abc", base, map[string]string{"com.docker.compose.project": "shop", "com.docker.compose.service": "web", "image": "nginx"}),
		line(t, "health_status: unhealthy", "abc", base, nil),
		line(t, "health_status: healthy", "abc", base, nil),
		line(t, "exec_start: sh -c ls", "abc", base, nil),
		line(t, "create", "abc", base, nil),
	)
	if !equal(kinds(got), []string{eventStarted, eventUnhealthy, eventHealthy}) {
		t.Fatalf("kinds = %v", kinds(got))
	}
	if got[0].StackID != "shop" || got[0].Service != "web" || got[0].Image != "nginx" {
		t.Fatalf("start event = %+v", got[0])
	}
}

func TestClassifyIgnoresOtherObjects(t *testing.T) {
	c := newEventClassifier()
	r := line(t, "create", "vol", time.Now(), nil)
	r.Type = "volume"
	if _, ok := c.classify(r); ok {
		t.Fatal("a volume event was kept")
	}
}

func TestParseHealPolicy(t *testing.T) {
	cases := []struct {
		labels map[string]string
		want   healPolicy
	}{
		{nil, healPolicy{Max: 3}},
		{map[string]string{"wharf.heal": "restart"}, healPolicy{Restart: true, Max: 3}},
		{map[string]string{"wharf.heal": " Restart ", "wharf.heal.max": "5"}, healPolicy{Restart: true, Max: 5}},
		{map[string]string{"wharf.heal": "off", "wharf.heal.max": "5"}, healPolicy{Max: 5}},
		{map[string]string{"wharf.heal": "restart", "wharf.heal.max": "0"}, healPolicy{Restart: true, Max: 3}},
		{map[string]string{"wharf.heal": "restart", "wharf.heal.max": "lots"}, healPolicy{Restart: true, Max: 3}},
		{map[string]string{"wharf.heal": "restart", "wharf.heal.max": "101"}, healPolicy{Restart: true, Max: 3}},
		{map[string]string{"wharf.heal": "recreate"}, healPolicy{Max: 3}},
	}
	for _, c := range cases {
		if got := parseHealPolicy(c.labels); got != c.want {
			t.Errorf("parseHealPolicy(%v) = %+v, want %+v", c.labels, got, c.want)
		}
	}
}

// healFixture is a healer with docker replaced.
type healFixture struct {
	h        *healer
	now      time.Time
	status   string
	restarts int
	restartE error
	emitted  []containerEvent
}

func newHealFixture() *healFixture {
	f := &healFixture{now: time.Unix(1_700_000_000, 0), status: "unhealthy"}
	f.h = newHealer(func(e containerEvent) { f.emitted = append(f.emitted, e) })
	f.h.now = func() time.Time { return f.now }
	f.h.health = func(string) string { return f.status }
	f.h.restart = func(string) error { f.restarts++; return f.restartE }
	return f
}

func (f *healFixture) unhealthyEvent() containerEvent {
	return containerEvent{TimeNano: f.now.UnixNano(), Kind: eventUnhealthy, ID: "abc", Name: "web-1"}
}

func TestHealRestartsAnUnhealthyContainer(t *testing.T) {
	f := newHealFixture()
	f.h.unhealthy(f.unhealthyEvent(), healPolicy{Restart: true, Max: 3})
	if f.restarts != 1 {
		t.Fatalf("restarts = %d, want 1", f.restarts)
	}
	if !equal(kinds(f.emitted), []string{eventHealed}) {
		t.Fatalf("emitted = %v", kinds(f.emitted))
	}
}

func TestHealLeavesAContainerThatDidNotAsk(t *testing.T) {
	f := newHealFixture()
	f.h.unhealthy(f.unhealthyEvent(), healPolicy{Restart: false, Max: 3})
	if f.restarts != 0 || len(f.emitted) != 0 {
		t.Fatalf("restarts=%d emitted=%v", f.restarts, kinds(f.emitted))
	}
}

func TestHealChecksTheContainerIsStillUnhealthy(t *testing.T) {
	for _, status := range []string{"healthy", "starting", ""} {
		f := newHealFixture()
		f.status = status
		f.h.unhealthy(f.unhealthyEvent(), healPolicy{Restart: true, Max: 3})
		if f.restarts != 0 || len(f.emitted) != 0 {
			t.Errorf("status %q: restarts=%d emitted=%v", status, f.restarts, kinds(f.emitted))
		}
	}
}

func TestHealIgnoresAReplayedEvent(t *testing.T) {
	f := newHealFixture()
	ev := f.unhealthyEvent()
	f.now = f.now.Add(healReplayLimit + time.Second)
	f.h.unhealthy(ev, healPolicy{Restart: true, Max: 3})
	if f.restarts != 0 {
		t.Fatalf("restarts = %d, want 0 for an event that old", f.restarts)
	}
}

func TestHealGivesUpOnceAfterTheLimit(t *testing.T) {
	f := newHealFixture()
	p := healPolicy{Restart: true, Max: 2}
	for i := 0; i < 5; i++ {
		f.now = f.now.Add(time.Minute)
		f.h.unhealthy(f.unhealthyEvent(), p)
	}
	if f.restarts != 2 {
		t.Fatalf("restarts = %d, want 2", f.restarts)
	}
	if !equal(kinds(f.emitted), []string{eventHealed, eventHealed, eventGaveUp}) {
		t.Fatalf("emitted = %v, want two heals and a single give-up", kinds(f.emitted))
	}
}

func TestHealTriesAgainOnceTheWindowHasPassed(t *testing.T) {
	f := newHealFixture()
	p := healPolicy{Restart: true, Max: 1}
	f.h.unhealthy(f.unhealthyEvent(), p)
	f.now = f.now.Add(healWindow + time.Minute)
	f.h.unhealthy(f.unhealthyEvent(), p)
	if f.restarts != 2 {
		t.Fatalf("restarts = %d, want 2 (the first one left the window)", f.restarts)
	}
}

func TestHealGivesUpAgainAfterARecoveryAndANewFailure(t *testing.T) {
	f := newHealFixture()
	p := healPolicy{Restart: true, Max: 1}
	f.h.unhealthy(f.unhealthyEvent(), p) // heals
	f.now = f.now.Add(time.Minute)
	f.h.unhealthy(f.unhealthyEvent(), p) // gives up
	f.h.healthy("abc")
	f.now = f.now.Add(time.Minute)
	f.h.unhealthy(f.unhealthyEvent(), p) // would give up again, and says so again
	if !equal(kinds(f.emitted), []string{eventHealed, eventGaveUp, eventGaveUp}) {
		t.Fatalf("emitted = %v", kinds(f.emitted))
	}
}

func TestHealReportsADockerFailure(t *testing.T) {
	f := newHealFixture()
	f.restartE = errors.New("no such container")
	f.h.unhealthy(f.unhealthyEvent(), healPolicy{Restart: true, Max: 3})
	if !equal(kinds(f.emitted), []string{eventHealFailed}) || f.emitted[0].Detail != "no such container" {
		t.Fatalf("emitted = %+v", f.emitted)
	}
}

func TestHandleRawEventStartsAHealFromTheContainersOwnLabels(t *testing.T) {
	hub := newEventHub()
	c := newEventClassifier()
	f := newHealFixture()
	f.h.now = time.Now
	base := time.Now()
	raw := line(t, "health_status: unhealthy", "abc", base, map[string]string{"wharf.heal": "restart"})
	done := make(chan struct{})
	f.h.restart = func(string) error { defer close(done); return nil }
	handleRawEvent(raw, c, f.h, hub)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("no restart was started")
	}
	if got := kinds(hub.take()); len(got) == 0 || got[0] != eventUnhealthy {
		t.Fatalf("queued = %v, want the unhealthy event first", got)
	}
}

func TestHubKeepsTheNewestWhenFull(t *testing.T) {
	hub := newEventHub()
	for i := 0; i < queueLimit+10; i++ {
		hub.push(containerEvent{Kind: eventStarted, ID: strconv.Itoa(i)})
	}
	got := hub.take()
	if len(got) != queueLimit || got[0].ID != "10" || got[len(got)-1].ID != strconv.Itoa(queueLimit+9) {
		t.Fatalf("len=%d first=%s last=%s", len(got), got[0].ID, got[len(got)-1].ID)
	}
}

func TestHubPutBackComesFirst(t *testing.T) {
	hub := newEventHub()
	hub.push(containerEvent{ID: "new"})
	hub.putBack([]containerEvent{{ID: "old1"}, {ID: "old2"}})
	got := hub.take()
	if len(got) != 3 || got[0].ID != "old1" || got[2].ID != "new" {
		t.Fatalf("got %+v", got)
	}
	if hub.take() != nil {
		t.Fatal("take did not empty the queue")
	}
}
