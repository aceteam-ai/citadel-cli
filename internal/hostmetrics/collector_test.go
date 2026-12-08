package hostmetrics

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

type sourceFunc func(context.Context, *Budget) (Snapshot, error)

func (f sourceFunc) Read(c context.Context, b *Budget) (Snapshot, error) { return f(c, b) }
func testLimits() Limits {
	return Limits{Timeout: time.Second, MaxReadBytes: 1 << 20, MaxFileBytes: 64 << 10, MaxFiles: 96, MaxSlots: 8, MaxSeries: 256, MaxOutputBytes: 64 << 10}
}
func collectSnapshot(t *testing.T, s Snapshot) (string, error) {
	t.Helper()
	c, e := New("4321", testLimits(), sourceFunc(func(context.Context, *Budget) (Snapshot, error) { return s, nil }))
	if e != nil {
		t.Fatal(e)
	}
	return c.Collect(context.Background())
}
func TestUnknownSensorsHaveNoFabricatedZero(t *testing.T) {
	out, e := collectSnapshot(t, Snapshot{})
	if e != nil {
		t.Fatal(e)
	}
	for _, f := range families {
		if !strings.Contains(out, `family="`+f+`"} 0`) {
			t.Fatalf("missing unknown family %s", f)
		}
	}
	if strings.Contains(out, "citadel_gpu_memory_used_bytes") || strings.Contains(out, "citadel_temperature_celsius") {
		t.Fatal("missing sensor became a zero")
	}
}
func TestLabelsAreFiniteAndDoNotExposeSourceIdentity(t *testing.T) {
	s := Snapshot{Groups: map[Family]Group{Disk: {true, []Reading{{DiskReadBytes, "private-user-secret-token-device", 100}}}, GPU: {true, []Reading{{GPUUtilizationRatio, "GPU-secret-uuid", 0.5}}}}}
	out, e := collectSnapshot(t, s)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Contains(out, "private") || strings.Contains(out, "secret") || strings.Contains(out, "GPU-") {
		t.Fatal("private source identity leaked")
	}
	if !strings.Contains(out, `citadel_disk_read_bytes_total{node_id="4321",slot="0"} 100`) {
		t.Fatal(out)
	}
}
func TestInvalidSamplesRefuseWholeScrape(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    Snapshot
	}{
		{"unknown family", Snapshot{Groups: map[Family]Group{familyCount: {}}}},
		{"unknown contains value", Snapshot{Groups: map[Family]Group{CPU: {false, []Reading{{CPUTicks, "host", 1}}}}}},
		{"wrong family", Snapshot{Groups: map[Family]Group{Memory: {true, []Reading{{CPUTicks, "host", 1}}}}}},
		{"invalid metric", Snapshot{Groups: map[Family]Group{CPU: {true, []Reading{{255, "host", 1}}}}}},
		{"NaN", Snapshot{Groups: map[Family]Group{CPU: {true, []Reading{{CPUTicks, "host", math.NaN()}}}}}},
		{"Inf", Snapshot{Groups: map[Family]Group{CPU: {true, []Reading{{CPUTicks, "host", math.Inf(1)}}}}}},
		{"negative counter", Snapshot{Groups: map[Family]Group{CPU: {true, []Reading{{CPUTicks, "host", -1}}}}}},
		{"invalid ratio", Snapshot{Groups: map[Family]Group{GPU: {true, []Reading{{GPUUtilizationRatio, "gpu", 2}}}}}},
		{"empty identity", Snapshot{Groups: map[Family]Group{CPU: {true, []Reading{{CPUTicks, "", 1}}}}}},
		{"huge identity", Snapshot{Groups: map[Family]Group{CPU: {true, []Reading{{CPUTicks, strings.Repeat("x", 129), 1}}}}}},
		{"duplicate", Snapshot{Groups: map[Family]Group{CPU: {true, []Reading{{CPUTicks, "host", 1}, {CPUTicks, "host", 2}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, e := collectSnapshot(t, tc.s)
			if e == nil || out != "" {
				t.Fatalf("published invalid samples: %q %v", out, e)
			}
		})
	}
}
func TestLimitsAndIdentityAreMandatory(t *testing.T) {
	src := sourceFunc(func(context.Context, *Budget) (Snapshot, error) { return Snapshot{}, nil })
	for _, id := range []string{"", "node-name", "0", "1\nsecret", "-1", strings.Repeat("1", 21)} {
		if _, e := New(id, testLimits(), src); e == nil {
			t.Fatal("accepted invalid identity")
		}
	}
	for _, mutate := range []func(*Limits){func(l *Limits) { l.Timeout = 0 }, func(l *Limits) { l.Timeout = 6 * time.Second }, func(l *Limits) { l.MaxSlots = 65 }, func(l *Limits) { l.MaxSeries = 4097 }, func(l *Limits) { l.MaxReadBytes = 0 }, func(l *Limits) { l.MaxFileBytes = 0 }, func(l *Limits) { l.MaxFiles = 129 }, func(l *Limits) { l.MaxOutputBytes = 513 << 10 }} {
		l := testLimits()
		mutate(&l)
		if _, e := New("1", l, src); e == nil {
			t.Fatal("accepted invalid limits")
		}
	}
}
func TestCapacityRefusalsAndStableSlots(t *testing.T) {
	current := Snapshot{Groups: map[Family]Group{
		Disk: {true, []Reading{{DiskReadBytes, "a", 1}}},
		GPU:  {true, []Reading{{GPUUtilizationRatio, "gpu-a", 0.5}}},
	}}
	limits := testLimits()
	limits.MaxSlots = 1
	c, _ := New("1", limits, sourceFunc(func(context.Context, *Budget) (Snapshot, error) { return current, nil }))
	if _, e := c.Collect(context.Background()); e != nil {
		t.Fatal(e)
	}
	// Disk churn is reclaimable: a vanished device frees its slot for reuse.
	current.Groups[Disk] = Group{true, []Reading{{DiskReadBytes, "b", 2}}}
	if out, e := c.Collect(context.Background()); e != nil || !strings.Contains(out, `citadel_disk_read_bytes_total{node_id="1",slot="0"} 2`) {
		t.Fatal("device churn did not reclaim the slot", out, e)
	}
	// Stable families keep their slots for the collector lifetime.
	current.Groups[GPU] = Group{true, []Reading{{GPUUtilizationRatio, "gpu-b", 0.25}}}
	if out, e := c.Collect(context.Background()); e == nil || out != "" {
		t.Fatal("stable-slot family churn was not refused", out, e)
	}
	current.Groups[GPU] = Group{true, []Reading{{GPUUtilizationRatio, "gpu-a", 0.5}}}
	if out, e := c.Collect(context.Background()); e != nil || !strings.Contains(out, `citadel_gpu_utilization_ratio{node_id="1",slot="0"} 0.5`) {
		t.Fatal("stable GPU slot moved", out, e)
	}
	limits = testLimits()
	limits.MaxSeries = 9
	c, _ = New("1", limits, sourceFunc(func(context.Context, *Budget) (Snapshot, error) { return current, nil }))
	if out, e := c.Collect(context.Background()); e == nil || out != "" {
		t.Fatal("series limit not enforced")
	}
	limits = testLimits()
	limits.MaxOutputBytes = 256
	c, _ = New("1", limits, sourceFunc(func(context.Context, *Budget) (Snapshot, error) { return Snapshot{}, nil }))
	if out, e := c.Collect(context.Background()); e == nil || out != "" {
		t.Fatal("output limit not enforced")
	}
}
func TestCancelledOrBusyCollectionNeverStartsAnotherRead(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	src := sourceFunc(func(ctx context.Context, _ *Budget) (Snapshot, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return Snapshot{}, nil
	})
	c, _ := New("1", testLimits(), src)
	done := make(chan error, 1)
	go func() { _, e := c.Collect(context.Background()); done <- e }()
	<-entered
	if _, e := c.Collect(context.Background()); e == nil {
		t.Fatal("overlapping collection")
	}
	close(release)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, e := c.Collect(ctx); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}
func TestSourceDeadlineAndErrorDoNotPublish(t *testing.T) {
	limits := testLimits()
	limits.Timeout = time.Millisecond
	c, _ := New("1", limits, sourceFunc(func(ctx context.Context, _ *Budget) (Snapshot, error) { <-ctx.Done(); return Snapshot{}, nil }))
	if out, e := c.Collect(context.Background()); out != "" || !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(out, e)
	}
	c, _ = New("1", testLimits(), sourceFunc(func(context.Context, *Budget) (Snapshot, error) {
		return Snapshot{}, errors.New("secret underlying cause")
	}))
	if out, e := c.Collect(context.Background()); out != "" || e == nil || strings.Contains(e.Error(), "secret") {
		t.Fatal(out, e)
	}
}

func TestBudgetCrossCheckCoversThermalWalkPinsAndJobs(t *testing.T) {
	l := testLimits()
	if e := l.validateBudget(0, l.MaxSlots); e != nil {
		t.Fatal(e)
	}
	if e := l.validateBudget(2, 0); e != nil {
		t.Fatal(e)
	}
	if e := l.validateBudget(-1, 0); e == nil {
		t.Fatal("negative process pin count accepted")
	}
	if e := l.validateBudget(0, -1); e == nil {
		t.Fatal("negative job capacity accepted")
	}
	if e := l.validateBudget(0, l.MaxSlots+1); e == nil {
		t.Fatal("job capacity above MaxSlots accepted; every scrape would fail")
	}
	tight := testLimits()
	tight.MaxFiles = fixedSourceFiles + tight.MaxSlots + 1
	if e := tight.validateBudget(1, 0); e != nil {
		t.Fatal(e)
	}
	tight.MaxFiles--
	if e := tight.validateBudget(1, 0); e == nil {
		t.Fatal("file budget below 5 fixed files + MaxSlots zones + pins accepted")
	}
}

// Disk and network identity churn (container links, ephemeral devices) must
// never exhaust the fixed slot budget. Keys are freed only when the family's
// snapshot group is Known and the key is absent from its readings; a new key
// takes the lowest free slot index; surviving keys never change slot; an
// unknown or missing group copies the committed slots unchanged; and a failed
// scrape never changes the committed slots.
func TestDiskAndNetworkSlotsAreReclaimable(t *testing.T) {
	snapshotFor := func(names ...string) Snapshot {
		var disks, nets []Reading
		for _, n := range names {
			disks = append(disks, Reading{DiskReadBytes, n, 2})
			nets = append(nets, Reading{NetworkReceiveBytes, n, 1})
		}
		return Snapshot{Groups: map[Family]Group{Disk: {true, disks}, Network: {true, nets}}}
	}
	copySlots := func(c *Collector) []map[string]int {
		out := make([]map[string]int, familyCount)
		for f := range c.slots {
			out[f] = make(map[string]int, len(c.slots[f]))
			for k, v := range c.slots[f] {
				out[f][k] = v
			}
		}
		return out
	}
	identityLines := func(out string) string {
		var kept []string
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "citadel_disk_read_bytes_total") || strings.HasPrefix(l, "citadel_network_received_bytes_total") {
				kept = append(kept, l)
			}
		}
		return strings.Join(kept, "\n")
	}
	t.Run("survivors keep their slot and new keys take the lowest free index", func(t *testing.T) {
		scrapes := []Snapshot{snapshotFor("a", "b", "c"), snapshotFor("b", "c", "d")}
		i := 0
		c, e := New("1", testLimits(), sourceFunc(func(context.Context, *Budget) (Snapshot, error) {
			s := scrapes[i]
			i++
			return s, nil
		}))
		if e != nil {
			t.Fatal(e)
		}
		out, e := c.Collect(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		for _, f := range []Family{Disk, Network} {
			want := map[string]int{"a": 0, "b": 1, "c": 2}
			if len(c.slots[int(f)]) != len(want) {
				t.Fatalf("scrape 1 family %d slots %v, want %v", f, c.slots[int(f)], want)
			}
			for k, v := range want {
				if c.slots[int(f)][k] != v {
					t.Fatalf("scrape 1 family %d key %q at slot %d, want %d", f, k, c.slots[int(f)][k], v)
				}
			}
		}
		if !strings.Contains(out, `citadel_disk_read_bytes_total{node_id="1",slot="1"} 2`) {
			t.Fatal("scrape 1 did not label b with its slot", out)
		}
		out, e = c.Collect(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		want := map[string]int{"b": 1, "c": 2, "d": 0}
		for _, f := range []Family{Disk, Network} {
			if len(c.slots[int(f)]) != len(want) {
				t.Fatalf("scrape 2 family %d slots %v, want %v", f, c.slots[int(f)], want)
			}
			for k, v := range want {
				if c.slots[int(f)][k] != v {
					t.Fatalf("scrape 2 family %d key %q at slot %d, want %d: survivor moved or freed index was not reused", f, k, c.slots[int(f)][k], v)
				}
			}
		}
		for _, line := range []string{
			`citadel_disk_read_bytes_total{node_id="1",slot="1"} 2`,
			`citadel_disk_read_bytes_total{node_id="1",slot="2"} 2`,
			`citadel_disk_read_bytes_total{node_id="1",slot="0"} 2`,
		} {
			if !strings.Contains(out, line) {
				t.Fatal("scrape 2 slot labels wrong, missing", line)
			}
		}
	})
	t.Run("unknown groups copy committed slots unchanged", func(t *testing.T) {
		var scrape int
		c, e := New("1", testLimits(), sourceFunc(func(context.Context, *Budget) (Snapshot, error) {
			scrape++
			if scrape == 2 {
				return Snapshot{Groups: map[Family]Group{}}, nil
			}
			return snapshotFor("a", "b", "c"), nil
		}))
		if e != nil {
			t.Fatal(e)
		}
		first, e := c.Collect(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		before := copySlots(c)
		if _, e := c.Collect(context.Background()); e != nil {
			t.Fatal("unknown-group scrape failed", e)
		}
		for _, f := range []Family{Disk, Network} {
			if !reflect.DeepEqual(c.slots[int(f)], before[int(f)]) {
				t.Fatalf("unknown group changed family %d slots: %v -> %v", f, before[int(f)], c.slots[int(f)])
			}
		}
		third, e := c.Collect(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		for _, f := range []Family{Disk, Network} {
			if !reflect.DeepEqual(c.slots[int(f)], before[int(f)]) {
				t.Fatalf("known scrape after the unknown group changed family %d slots: %v -> %v", f, before[int(f)], c.slots[int(f)])
			}
		}
		if identityLines(third) != identityLines(first) {
			t.Fatalf("slot labels changed across the unknown group:\nfirst:\n%s\nafter:\n%s", identityLines(first), identityLines(third))
		}
	})
	t.Run("distinct-name churn stays inside the budget and failed scrapes change nothing", func(t *testing.T) {
		limits := testLimits() // MaxSlots = 8
		var scrape int
		bad := false
		src := sourceFunc(func(context.Context, *Budget) (Snapshot, error) {
			if bad {
				// Fails during staging, after the pending slots were allocated.
				return Snapshot{Groups: map[Family]Group{CPU: {true, []Reading{{CPUTicks, "host", math.NaN()}}}}}, nil
			}
			var disks, nets []Reading
			for i := 0; i < 3; i++ {
				name := "if" + strconv.Itoa(scrape*3+i)
				disks = append(disks, Reading{DiskReadBytes, name, 2})
				nets = append(nets, Reading{NetworkReceiveBytes, name, 1})
			}
			scrape++
			return Snapshot{Groups: map[Family]Group{
				Disk:    {true, disks},
				Network: {true, nets},
				GPU:     {true, []Reading{{GPUUtilizationRatio, "stable-gpu", 0.5}}},
			}}, nil
		})
		c, e := New("1", limits, src)
		if e != nil {
			t.Fatal(e)
		}
		for i := 0; i < 3*limits.MaxSlots; i++ {
			out, e := c.Collect(context.Background())
			if e != nil {
				t.Fatalf("scrape %d of the churn run failed: %v", i, e)
			}
			if strings.Count(out, "citadel_disk_read_bytes_total") != 3 || strings.Count(out, "citadel_network_received_bytes_total") != 3 {
				t.Fatalf("scrape %d did not publish exactly the three live churn names:\n%s", i, out)
			}
		}
		before := copySlots(c)
		bad = true
		if out, e := c.Collect(context.Background()); e == nil || out != "" {
			t.Fatal("invalid scrape published output", out, e)
		}
		for f := range c.slots {
			if !reflect.DeepEqual(c.slots[f], before[f]) {
				t.Fatalf("failed scrape changed family %d slots: %v -> %v", f, before[f], c.slots[f])
			}
		}
		bad = false
		if _, e := c.Collect(context.Background()); e != nil {
			t.Fatal(e)
		}
		if len(c.slots[int(Disk)]) != 3 || len(c.slots[int(Network)]) != 3 {
			t.Fatalf("churn did not stay inside the slot budget: %v %v", c.slots[int(Disk)], c.slots[int(Network)])
		}
		if c.slots[int(GPU)]["stable-gpu"] != 0 {
			t.Fatal("a stable family slot moved", c.slots[int(GPU)])
		}
	})
}
