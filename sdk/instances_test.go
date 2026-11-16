package sdk

import (
	"math"
	"sync"
	"testing"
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
