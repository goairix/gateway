package sdk

import (
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestInstanceSetSelect(t *testing.T) {
	for _, rule := range []BalanceRule{RoundRobin, Random, WeightedRoundRobin} {
		t.Run(string(rule), func(t *testing.T) {
			set := NewInstanceSet([]ServiceInstance{
				{ID: "b", Weight: 3}, {ID: "a", Weight: 1},
			})
			counts := make(map[string]int)
			for i := 0; i < 400; i++ {
				instance, err := set.Select(rule)
				if err != nil || instance == nil {
					t.Fatalf("Select() = %v, %v", instance, err)
				}
				if instance.ID != "a" && instance.ID != "b" {
					t.Fatalf("selected unknown instance %+v", instance)
				}
				counts[instance.ID]++
				if rule == RoundRobin && instance.ID != []string{"a", "b"}[i%2] {
					t.Fatalf("round robin selected %q at position %d", instance.ID, i)
				}
			}
			if rule == WeightedRoundRobin && (counts["a"] != 100 || counts["b"] != 300) {
				t.Fatalf("wrong weighted distribution: %v", counts)
			}
		})
	}
}

func TestInstanceSetEmpty(t *testing.T) {
	set := NewInstanceSet(nil)
	if instance, err := set.Select(); instance != nil || err != nil {
		t.Fatalf("empty Select() = %v, %v", instance, err)
	}
	if all := set.All(); all == nil || len(all) != 0 {
		t.Fatalf("All() = %v, want empty list", all)
	}
	for _, rule := range []BalanceRule{RoundRobin, Random, WeightedRoundRobin} {
		if instance, err := set.Select(rule); instance != nil || err != nil {
			t.Fatalf("empty Select(%q) = %v, %v", rule, instance, err)
		}
	}
	if _, err := set.Select("unknown"); err == nil {
		t.Fatal("unknown rule should return an error")
	}
}

func TestInstanceSetSelectDefault(t *testing.T) {
	set := NewInstanceSet([]ServiceInstance{{ID: "a"}, {ID: "b"}})
	for i, rules := range [][]BalanceRule{nil, {RoundRobin}, nil} {
		instance, err := set.Select(rules...)
		if err != nil || instance == nil || instance.ID != []string{"a", "b", "a"}[i] {
			t.Fatalf("Select(%v) = %v, %v", rules, instance, err)
		}
	}
	if _, err := set.Select(Random, WeightedRoundRobin); err == nil {
		t.Fatal("multiple rules should return an error")
	}
}

func TestInstanceSetUpdateAndCopies(t *testing.T) {
	source := []ServiceInstance{{ID: "a", Weight: 1, Metadata: map[string]string{"env": "test"}}, {ID: "b", Weight: 3}}
	set := NewInstanceSet(source)
	source[0].Metadata["env"] = "changed"
	all := set.All()
	all[0].ID = "changed"
	all[0].Metadata["env"] = "changed"
	first, err := set.Select(RoundRobin)
	if err != nil || first.ID != "a" || first.Metadata["env"] != "test" {
		t.Fatalf("caller changed cache: %v, %v", first, err)
	}
	first.Metadata["env"] = "changed"
	if set.All()[0].Metadata["env"] != "test" {
		t.Fatal("Select exposed cached metadata")
	}
	set.Update(set.All())
	second, err := set.Select(RoundRobin)
	if err != nil || second.ID != "b" {
		t.Fatalf("refresh reset round robin: %v, %v", second, err)
	}
	counts := make(map[string]int)
	for i := 0; i < 4; i++ {
		instance, err := set.Select(WeightedRoundRobin)
		if err != nil {
			t.Fatal(err)
		}
		counts[instance.ID]++
		set.Update(set.All())
	}
	if counts["a"] != 1 || counts["b"] != 3 {
		t.Fatalf("refresh reset weighted state: %v", counts)
	}
	set.Update([]ServiceInstance{{ID: "a", Weight: 3}, {ID: "b", Weight: 1}})
	counts = make(map[string]int)
	for i := 0; i < 4; i++ {
		instance, err := set.Select(WeightedRoundRobin)
		if err != nil {
			t.Fatal(err)
		}
		counts[instance.ID]++
	}
	if counts["a"] != 3 || counts["b"] != 1 {
		t.Fatalf("weight change ignored: %v", counts)
	}
	set.Update([]ServiceInstance{{ID: "c", Weight: 1}})
	for _, rule := range []BalanceRule{RoundRobin, Random, WeightedRoundRobin} {
		instance, err := set.Select(rule)
		if err != nil || instance.ID != "c" {
			t.Fatalf("selected removed instance: %v, %v", instance, err)
		}
	}
	set.Update(nil)
	if instance, err := set.Select(WeightedRoundRobin); instance != nil || err != nil {
		t.Fatalf("cleared set = %v, %v", instance, err)
	}
}

func TestInstanceSetWeightBounds(t *testing.T) {
	for _, weight := range []int{-1, 0, math.MaxInt} {
		set := NewInstanceSet([]ServiceInstance{{ID: "a", Weight: weight}, {ID: "b", Weight: weight}})
		for i := 0; i < 4; i++ {
			instance, err := set.Select(WeightedRoundRobin)
			if err != nil || instance.ID != []string{"a", "b"}[i%2] {
				t.Fatalf("weight %d: Select() = %v, %v", weight, instance, err)
			}
		}
	}
}

func TestInstanceSetConcurrent(t *testing.T) {
	set := NewInstanceSet([]ServiceInstance{{ID: "a"}, {ID: "b"}})
	var wg sync.WaitGroup
	for _, rule := range []BalanceRule{RoundRobin, Random, WeightedRoundRobin} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				instance, err := set.Select(rule)
				if err != nil || instance == nil {
					t.Errorf("Select() = %v, %v", instance, err)
				}
				set.All()
			}
		}()
	}
	for i := 0; i < 100; i++ {
		set.Update([]ServiceInstance{{ID: "a"}, {ID: "b"}})
	}
	wg.Wait()
}

func TestInstanceSetApply(t *testing.T) {
	set := NewInstanceSet([]ServiceInstance{{ID: "a", Weight: 1}, {ID: "b", Weight: 3}})
	first, err := set.Select()
	if err != nil || first.ID != "a" {
		t.Fatal(first, err)
	}
	updated := ServiceInstance{ID: "b", Host: "new", Weight: 3, Metadata: map[string]string{"env": "test"}}
	set.Apply(map[string]*ServiceInstance{"b": &updated})
	updated.Metadata["env"] = "changed"
	second, err := set.Select()
	if err != nil || second.ID != "b" || second.Host != "new" || second.Metadata["env"] != "test" {
		t.Fatal(second, err)
	}
	counts := make(map[string]int)
	for i := 0; i < 4; i++ {
		selected, err := set.Select(WeightedRoundRobin)
		if err != nil {
			t.Fatal(err)
		}
		counts[selected.ID]++
		set.Apply(map[string]*ServiceInstance{selected.ID: selected})
	}
	if counts["a"] != 1 || counts["b"] != 3 {
		t.Fatalf("unchanged updates reset weights: %v", counts)
	}
	set.Apply(map[string]*ServiceInstance{"a": nil, "b": nil, "c": {ID: "c", Weight: 1}})
	for _, rule := range []BalanceRule{RoundRobin, Random, WeightedRoundRobin} {
		selected, err := set.Select(rule)
		if err != nil || selected == nil || selected.ID != "c" {
			t.Fatal(selected, err)
		}
	}
	set.Apply(map[string]*ServiceInstance{"c": nil})
	if all := set.All(); all == nil || len(all) != 0 {
		t.Fatalf("deleted instances retained: %+v", all)
	}
}

func TestInstanceSetSnapshotIsolation(t *testing.T) {
	set := NewInstanceSet([]ServiceInstance{{ID: "a", Metadata: map[string]string{"env": "old"}}, {ID: "b"}})
	previous := set.snapshot()
	set.Apply(map[string]*ServiceInstance{"a": {ID: "a", Metadata: map[string]string{"env": "new"}}, "b": nil})
	if len(previous.instances) != 2 || previous.instances[0].Metadata["env"] != "old" || previous.instances[1].ID != "b" {
		t.Fatalf("published snapshot was mutated: %+v", previous.instances)
	}
	unchanged := set.snapshot()
	set.Apply(map[string]*ServiceInstance{"a": {ID: "a", Metadata: map[string]string{"env": "new"}}, "missing": nil})
	if set.snapshot() != unchanged {
		t.Fatal("unchanged event rebuilt the snapshot")
	}
	set.Update(set.All())
	if set.snapshot() != unchanged {
		t.Fatal("unchanged refresh rebuilt the snapshot")
	}
	set.Apply(map[string]*ServiceInstance{"a": nil})
	if set.state.Load() != nil {
		t.Fatal("empty set retained its snapshot")
	}
}

func TestInstanceSetStatusAndRegisteredAtUpdateWithoutResettingWeights(t *testing.T) {
	t1 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Second)
	set := NewInstanceSet([]ServiceInstance{
		{ID: "a", Weight: 1, Status: StatusUp, RegisteredAt: t1},
		{ID: "b", Weight: 3, Status: StatusUp, RegisteredAt: t1},
	})
	weightsBefore := set.snapshot().weights

	set.Update([]ServiceInstance{
		{ID: "a", Weight: 1, Status: StatusUp, RegisteredAt: t2},
		{ID: "b", Weight: 3, Status: StatusDraining, RegisteredAt: t1},
	})
	all := set.All()
	if !all[0].RegisteredAt.Equal(t2) || all[1].Status != StatusDraining {
		t.Fatalf("Update did not apply Status/RegisteredAt changes: %+v", all)
	}
	if set.snapshot().weights != weightsBefore {
		t.Fatal("Status/RegisteredAt update unexpectedly reset weighted round-robin state")
	}
}

func TestInstanceSetPreservesEmptyMetadata(t *testing.T) {
	set := NewInstanceSet([]ServiceInstance{{ID: "a"}})
	set.Update([]ServiceInstance{{ID: "a", Metadata: map[string]string{}}})
	if set.All()[0].Metadata == nil {
		t.Fatal("Update changed empty metadata into nil")
	}
	set.Apply(map[string]*ServiceInstance{"a": {ID: "a"}})
	if set.All()[0].Metadata != nil {
		t.Fatal("Apply changed nil metadata into an empty map")
	}
}

func TestInstanceSetConcurrentChanges(t *testing.T) {
	set := NewInstanceSet([]ServiceInstance{{ID: "a", Weight: 1}, {ID: "b", Weight: 3}})
	var wg sync.WaitGroup
	for _, rule := range []BalanceRule{RoundRobin, Random, WeightedRoundRobin} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				selected, err := set.Select(rule)
				if err != nil || selected == nil || (selected.ID != "a" && selected.ID != "b") {
					t.Errorf("Select() = %v, %v", selected, err)
				}
				set.All()
			}
		}()
	}
	for i := 0; i < 1000; i++ {
		set.Apply(map[string]*ServiceInstance{"a": {ID: "a", Weight: i%5 + 1, Metadata: map[string]string{"env": "test"}}, "b": nil})
		set.Update([]ServiceInstance{{ID: "a", Weight: 1}, {ID: "b", Weight: 3}})
	}
	wg.Wait()
}

func TestInstanceSetSelectEndpoint(t *testing.T) {
	var set InstanceSet
	host, port, ok, err := set.SelectEndpoint()
	if host != "" || port != 0 || ok || err != nil {
		t.Fatalf("empty SelectEndpoint() = %q %d %t %v", host, port, ok, err)
	}
	for _, rules := range [][]BalanceRule{{"invalid"}, {RoundRobin, Random}} {
		if _, _, ok, err := set.SelectEndpoint(rules...); err == nil || ok {
			t.Fatalf("SelectEndpoint(%v) = ok %t, err %v", rules, ok, err)
		}
	}

	set.Update([]ServiceInstance{{ID: "c", Port: 3, Weight: -1}, {ID: "b", Port: 2, Weight: 1}, {ID: "a", Port: 1}})
	check := func(rule BalanceRule, want int) {
		t.Helper()
		_, port, ok, err := set.SelectEndpoint(rule)
		if err != nil || !ok || port != want {
			t.Fatalf("SelectEndpoint(%q) = port %d, ok %t, err %v; want port %d", rule, port, ok, err, want)
		}
	}
	check(WeightedRoundRobin, 1)
	check(RoundRobin, 1)
	check(RoundRobin, 2)
	set.Apply(map[string]*ServiceInstance{"c": {Host: "::1", Port: 3, Weight: 0}})
	check(WeightedRoundRobin, 2)
	all := set.All()
	all[0].Version = "new"
	set.Update(all)
	host, port, ok, err = set.SelectEndpoint(WeightedRoundRobin)
	if host != "::1" || port != 3 || !ok || err != nil {
		t.Fatalf("SelectEndpoint() = %q %d %t %v", host, port, ok, err)
	}
	selected, err := set.Select(WeightedRoundRobin)
	if err != nil || selected == nil || selected.ID != "a" {
		t.Fatalf("weighted cycle Select() = %v, %v", selected, err)
	}
}

func TestInstanceSetMixedWeightBounds(t *testing.T) {
	set := NewInstanceSet([]ServiceInstance{{ID: "a", Weight: math.MaxInt}, {ID: "b", Weight: math.MaxInt / 2}, {ID: "c", Weight: -1}})
	for _, want := range []string{"a", "b", "a", "a", "b", "a"} {
		got, err := set.Select(WeightedRoundRobin)
		if err != nil || got == nil || got.ID != want {
			t.Fatalf("Select() = %v %v, want %s", got, err, want)
		}
	}
}

func TestInstanceSetMergeChanges(t *testing.T) {
	set := NewInstanceSet([]ServiceInstance{{ID: "b"}, {ID: "f"}, {ID: "g"}, {ID: "m"}})
	previous := set.snapshot()
	update := &ServiceInstance{ID: "ignored", Metadata: map[string]string{"version": "original"}}
	set.Apply(map[string]*ServiceInstance{
		"a": update, "b": nil, "c": update, "d": update, "f": update, "g": nil, "h": nil, "z": update,
	})
	update.Metadata["version"] = "external"
	all := set.All()
	want := []string{"a", "c", "d", "f", "m", "z"}
	if len(all) != len(want) {
		t.Fatalf("All() = %v", all)
	}
	for i, id := range want {
		if all[i].ID != id || (id != "m" && all[i].Metadata["version"] != "original") {
			t.Fatalf("All()[%d] = %+v", i, all[i])
		}
	}
	if previous.instances[0].ID != "b" || previous.instances[1].Metadata != nil || update.ID != "ignored" {
		t.Fatal("Apply mutated its inputs or the previous snapshot")
	}
}

func TestInstanceSetMixedWeightCycle(t *testing.T) {
	unit := math.MaxInt / 11
	for _, tc := range []struct {
		name    string
		weights []int
		cached  bool
	}{
		{"common divisor", []int{6, 9, 15}, true},
		{"ties", []int{3, 0, 3, -1}, true},
		{"extreme ratio", []int{math.MaxInt, 1}, false},
		{"floating point rounding", []int{2 * unit, 3 * unit, 5 * unit}, strconv.IntSize == 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instances := make([]ServiceInstance, len(tc.weights))
			for i, weight := range tc.weights {
				instances[i] = ServiceInstance{ID: fmt.Sprint(i), Port: i, Weight: weight}
			}
			set := NewInstanceSet(instances)
			current := make([]float64, len(instances))
			for i := range 150 {
				switch i {
				case 4, 17:
					instances[0].Version = fmt.Sprint(i)
					set.Apply(map[string]*ServiceInstance{"0": &instances[0]})
				case 71:
					state := set.snapshot().weights
					if got := len(state.cycle) > 0; got != tc.cached {
						t.Fatalf("cached cycle = %t, want %t", got, tc.cached)
					}
					instances[0].Weight = 2
					set.Update(instances)
					clear(current)
				}
				want, total := 0, 0.0
				for j, instance := range instances {
					weight := float64(max(instance.Weight, 1))
					current[j] += weight
					total += weight
					if current[j] > current[want] {
						want = j
					}
				}
				current[want] -= total
				_, got, ok, err := set.SelectEndpoint(WeightedRoundRobin)
				if err != nil || !ok || got != want {
					t.Fatalf("step %d got port %d, ok %t, err %v; want port %d", i, got, ok, err, want)
				}
			}
		})
	}
}

func benchmarkPool(size int) []ServiceInstance {
	instances := make([]ServiceInstance, size)
	for i := range instances {
		instances[i] = ServiceInstance{ID: fmt.Sprintf("%05d", i*2), Host: "localhost", Port: i, Weight: 1, Metadata: map[string]string{"env": "test"}}
	}
	return instances
}

func BenchmarkInstanceSetApply(b *testing.B) {
	const size = 4096
	for _, batch := range []int{1, 64} {
		b.Run(fmt.Sprintf("batch=%d", batch), func(b *testing.B) {
			set := NewInstanceSet(benchmarkPool(size))
			add, remove := map[string]*ServiceInstance{}, map[string]*ServiceInstance{}
			for i := range batch {
				id := fmt.Sprintf("%05d", i*size/batch*2+1)
				add[id] = &ServiceInstance{Weight: 1}
				remove[id] = nil
			}
			b.ReportAllocs()
			for b.Loop() {
				set.Apply(add)
				set.Apply(remove)
			}
		})
	}
}

func BenchmarkInstanceSetSelect(b *testing.B) {
	set := NewInstanceSet(benchmarkPool(4096))
	for _, rule := range []BalanceRule{WeightedRoundRobin, RoundRobin} {
		b.Run(string(rule), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				set.Select(rule)
			}
		})
	}
}

func BenchmarkInstanceSetSelectEndpoint(b *testing.B) {
	set := NewInstanceSet(benchmarkPool(4096))
	for _, rule := range []BalanceRule{WeightedRoundRobin, RoundRobin} {
		b.Run(string(rule), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				set.SelectEndpoint(rule)
			}
		})
	}
}

func BenchmarkInstanceSetMixedWeights(b *testing.B) {
	instances := benchmarkPool(1024)
	period := 0
	for i := range instances {
		instances[i].Weight = i%3 + 1
		period += instances[i].Weight
	}
	set := NewInstanceSet(instances)
	for range period {
		set.SelectEndpoint(WeightedRoundRobin)
	}
	b.ReportAllocs()
	for b.Loop() {
		set.SelectEndpoint(WeightedRoundRobin)
	}
}
