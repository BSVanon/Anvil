package channels

import (
	"reflect"
	"strings"
	"testing"
)

// CH2-F: the operator's view carries metadata only: no BEEF, no key, no
// signature field, at any depth (MF-CH F6). The payer's identity key is the one
// identity it names.
func TestSummaryCarriesNoKeysSignaturesOrBEEFs(t *testing.T) {
	typ := reflect.TypeOf(Summary{})
	for _, leak := range summaryLeaks("Summary", typ, map[reflect.Type]bool{}) {
		t.Error(leak)
	}
	for i := 0; i < typ.NumField(); i++ {
		if typ.Field(i).Type.Kind() == reflect.Slice {
			t.Errorf("Summary.%s is a slice (a BEEF?)", typ.Field(i).Name)
		}
	}
	if _, ok := typ.FieldByName("CloseTx"); ok {
		t.Error("Summary carries the raw close bytes")
	}
}

// summaryLeaks walks typ through structs, pointers, slices, arrays and maps
// and lists every field whose Go name or JSON name holds secret material.
func summaryLeaks(path string, typ reflect.Type, seen map[reflect.Type]bool) []string {
	var leaks []string
	switch typ.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		if typ.Kind() == reflect.Slice && typ.Elem().Kind() == reflect.Uint8 {
			leaks = append(leaks, path+" is a byte slice (a BEEF?)")
		}
		leaks = append(leaks, summaryLeaks(path+"[]", typ.Elem(), seen)...)
	case reflect.Map:
		leaks = append(leaks, summaryLeaks(path+"{key}", typ.Key(), seen)...)
		leaks = append(leaks, summaryLeaks(path+"{}", typ.Elem(), seen)...)
	case reflect.Struct:
		if seen[typ] {
			return nil
		}
		seen[typ] = true
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			here := path + "." + field.Name
			if field.Name != "PayerIdentityKey" {
				jsonName, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				names := strings.ToLower(field.Name + " " + jsonName)
				for _, banned := range []string{"key", "beef", "sig", "secret", "priv", "seed", "token", "password"} {
					if strings.Contains(names, banned) {
						leaks = append(leaks, here+" leaks "+banned+" material")
					}
				}
			}
			leaks = append(leaks, summaryLeaks(here, field.Type, seen)...)
		}
	}
	return leaks
}

// F6: the walk reaches a secret-named field in a struct nested under a slice
// of pointers, and passes a clean nested type.
func TestSummaryWalkFindsNestedSecretFields(t *testing.T) {
	type inner struct{ SigningKey string }
	type dirty struct {
		Plain string
		Deep  []*inner
	}
	type clean struct{ Items []struct{ Name string } }
	if len(summaryLeaks("dirty", reflect.TypeOf(dirty{}), map[reflect.Type]bool{})) == 0 {
		t.Fatal("a secret-named field inside a slice of pointers to structs was not caught")
	}
	if leaks := summaryLeaks("clean", reflect.TypeOf(clean{}), map[reflect.Type]bool{}); len(leaks) != 0 {
		t.Fatalf("a clean nested type was flagged: %v", leaks)
	}
}

// List pages in channelId order with a bounded page; Describe reads one.
func TestListPagesInOrderAndBounded(t *testing.T) {
	f := activeChannelFixture(t)
	page, next, total := f.service.List("", 0)
	if total != 1 || len(page) != 1 || next != "" || page[0].ChannelID != f.channelID || page[0].State != StateActive {
		t.Fatalf("list = %+v next %q total %d", page, next, total)
	}
	if page[0].DepositValue == 0 || page[0].PayerIdentityKey != f.record.PayerIdentityKey {
		t.Fatalf("summary lacks deposit or payer identity: %+v", page[0])
	}
	page, next, _ = f.service.List(f.channelID, 10)
	if len(page) != 0 || next != "" {
		t.Fatalf("after the last id = %+v next %q", page, next)
	}
	if _, _, total := f.service.List("", maxListLimit+100); total != 1 {
		t.Fatalf("oversized limit total = %d", total)
	}
	summary, err := f.service.Describe(f.channelID)
	if err != nil || summary.ChannelID != f.channelID {
		t.Fatalf("describe = %+v, %v", summary, err)
	}
	if _, err := f.service.Describe(strings.Repeat("00", 32)); ErrorCode(err) != CodeUnknownChannel {
		t.Fatalf("describe unknown = %v", err)
	}
}

// OperatorClose closes at the latest split through the scheduler, so the
// first broadcast precedes the answer; with no update it is nothing-to-close
// and a replay returns the stored closing record without a second broadcast.
func TestOperatorCloseBroadcastsTheLatestSplitNow(t *testing.T) {
	f, _, broadcaster, _ := scheduledFixture(t)
	if _, err := f.service.OperatorClose(f.ctx, f.channelID); ErrorCode(err) != CodeNothingToClose {
		t.Fatalf("close with no update = %v", err)
	}
	f.accept(1, 250)
	record, err := f.service.OperatorClose(f.ctx, f.channelID)
	if err != nil || record.State != StateClosing || broadcaster.count() != 1 || record.CloseBroadcastHeight == 0 {
		t.Fatalf("operator close = %+v, %v, %d broadcasts", record, err, broadcaster.count())
	}
	again, err := f.service.OperatorClose(f.ctx, f.channelID)
	if err != nil || again.CloseTxID != record.CloseTxID || broadcaster.count() != 1 {
		t.Fatalf("replay = %+v, %v, %d broadcasts", again, err, broadcaster.count())
	}
	if _, err := f.service.OperatorClose(f.ctx, strings.Repeat("00", 32)); ErrorCode(err) != CodeUnknownChannel {
		t.Fatalf("unknown = %v", err)
	}
}

// DoctorCounts: a running scheduler with nothing due is clean; an accepted
// update past L − M that is not yet broadcast is overdue; an unconfirmed close
// within 6 blocks of L is near the lock.
func TestDoctorCountsFollowTheRecords(t *testing.T) {
	f, scheduler, _, _ := scheduledFixture(t)
	counts := f.service.DoctorCounts(f.ctx)
	if counts.SchedulerRunning || counts.Overdue != 0 || counts.NearLock != 0 || counts.WriteUncertain != 0 || counts.AwaitingRecheck != 0 {
		t.Fatalf("idle counts = %+v", counts)
	}
	scheduler.Start(f.ctx)
	defer scheduler.Stop()
	f.accept(1, 250)
	record, _ := f.store.Get(f.channelID)
	f.chain.height = record.CloseDueHeight
	if counts = f.service.DoctorCounts(f.ctx); !counts.SchedulerRunning || counts.Overdue != 1 {
		t.Fatalf("due, not broadcast = %+v", counts)
	}
	scheduler.Pass(f.ctx)
	if counts = f.service.DoctorCounts(f.ctx); counts.Overdue != 0 || counts.NearLock != 0 {
		t.Fatalf("after the close = %+v", counts)
	}
	f.chain.height = record.RefundLockTime - 3
	if counts = f.service.DoctorCounts(f.ctx); counts.NearLock != 1 {
		t.Fatalf("near the lock = %+v", counts)
	}
}
