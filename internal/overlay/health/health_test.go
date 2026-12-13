package health

import (
	"errors"
	"testing"
	"time"
)

func TestRecordAndSnapshot(t *testing.T) {
	r := New()
	if s := r.Snapshot(); s.Total != 0 || s.ByTopic != nil || !s.SelfTestOK {
		t.Fatalf("empty registry should snapshot empty, got %+v", s)
	}
	r.RecordLookupError("tm_kvstore", errors.New("parse beef: boom"))
	r.RecordLookupError("tm_kvstore", errors.New("parse beef: boom2"))
	r.RecordLookupError("tm_uhrp", errors.New("nope"))

	s := r.Snapshot()
	if s.Total != 3 || s.RecentTotal != 3 {
		t.Fatalf("want total=3 recent=3, got total=%d recent=%d", s.Total, s.RecentTotal)
	}
	kv := s.ByTopic["tm_kvstore"]
	if kv.Total != 2 || kv.Recent1h != 2 {
		t.Fatalf("kvstore want 2/2, got %d/%d", kv.Total, kv.Recent1h)
	}
	if kv.LastError != "lookup indexing failed" {
		t.Fatalf("want fixed last error, got %q", kv.LastError)
	}
	if s.ByTopic["tm_uhrp"].Total != 1 {
		t.Fatalf("uhrp want 1, got %d", s.ByTopic["tm_uhrp"].Total)
	}
}

func TestSelfTestThreshold(t *testing.T) {
	r := New()
	for i := 0; i < SelfTestFailureThreshold-1; i++ {
		r.RecordLookupError("tm_test", errors.New("fixture"))
	}
	if !r.Snapshot().SelfTestOK {
		t.Fatal("self-test failed below the sustained-error threshold")
	}
	r.RecordLookupError("tm_test", errors.New("fixture"))
	if r.Snapshot().SelfTestOK {
		t.Fatal("self-test stayed healthy at the sustained-error threshold")
	}
}

func TestNilSafe(t *testing.T) {
	var r *Registry
	r.RecordLookupError("t", errors.New("x")) // nil receiver: must not panic
	r2 := New()
	r2.RecordLookupError("t", nil) // nil error: no-op
	if r2.Snapshot().Total != 0 {
		t.Fatal("nil error must not record")
	}
}

func TestTopicQuotaUsedPercent(t *testing.T) {
	for _, test := range []struct {
		name string
		q    TopicQuota
		want int
	}{
		{"not counted", TopicQuota{Bytes: 80, QuotaBytes: 100}, 0},
		{"no quota", TopicQuota{Counted: true, Bytes: 80}, 0},
		{"floor", TopicQuota{Counted: true, Bytes: 79, QuotaBytes: 100}, 79},
		{"threshold", TopicQuota{Counted: true, Bytes: 80, QuotaBytes: 100}, 80},
		{"full", TopicQuota{Counted: true, Bytes: 100, QuotaBytes: 100}, 100},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.q.UsedPercent(); got != test.want {
				t.Fatalf("UsedPercent() = %d, want %d", got, test.want)
			}
		})
	}
}

func TestRollingWindowPrune(t *testing.T) {
	now := time.Now()
	old := now.Add(-2 * time.Hour).UnixNano()
	fresh := now.Add(-1 * time.Minute).UnixNano()
	got := pruneOld([]int64{old, old, fresh}, now)
	if len(got) != 1 || got[0] != fresh {
		t.Fatalf("prune should keep only the fresh timestamp, got %v", got)
	}
}
