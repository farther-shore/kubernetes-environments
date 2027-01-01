package database

import (
	"testing"
	"time"
)

func TestWaitingAsksLessOftenAsTimePasses(t *testing.T) {
	for _, c := range []struct{ retry, waited, want time.Duration }{
		{30 * time.Second, time.Minute, 30 * time.Second},
		{30 * time.Second, 20 * time.Minute, 2 * time.Minute},
		{30 * time.Second, 3 * time.Hour, 5 * time.Minute},
		{10 * time.Minute, 3 * time.Hour, 10 * time.Minute}, // what the provider asked for wins when longer
		{5 * time.Second, 3 * time.Hour, 5 * time.Second},   // the provider is busy: stay quick
	} {
		if got := backoff(c.retry, c.waited); got != c.want {
			t.Errorf("backoff(%s, waited %s) = %s, want %s", c.retry, c.waited, got, c.want)
		}
	}
}

func TestBindingsAreReadInOrder(t *testing.T) {
	got := refs(Config{BindingRef: &BindingRef{Name: "main"}, Bindings: []BindingRef{{Name: "analytics", Prefix: "ANALYTICS_"}}})
	if len(got) != 2 || got[0].Name != "main" || got[1].Prefix != "ANALYTICS_" {
		t.Errorf("refs = %+v", got)
	}
	if len(refs(Config{})) != 0 {
		t.Error("no bindings")
	}
}
