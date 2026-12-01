package store_test

import (
	"os"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/store"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

func open(t *rapid.T, dir string) *store.Store {
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func tmp(t *testing.T) string {
	d, err := os.MkdirTemp("", "awstore")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func sameTimes(a, b time.Time) bool { return a.Equal(b) }

// D3: every stored type decodes back to the same value (through a fresh Store).
func TestPropStoreRoundTrip(t *testing.T) {
	base := tmp(t)
	rapid.Check(t, func(t *rapid.T) {
		dir, _ := os.MkdirTemp(base, "s")
		s := open(t, dir)
		set := testgen.Settings().Draw(t, "settings")
		keys := testgen.PushKeys().Draw(t, "keys")
		proj := testgen.Project().Draw(t, "project")
		sub := testgen.Subscription().Draw(t, "sub")
		not := testgen.Notified().Draw(t, "notified")
		rec := testgen.ExitRecord().Draw(t, "record")
		for _, err := range []error{s.PutSettings(set), s.PutKeys(keys), s.PutProject(proj), s.PutSubscription(sub), s.PutNotified(not), s.AppendHistory(rec)} {
			if err != nil {
				t.Fatal(err)
			}
		}
		r := open(t, dir) // reload from disk
		gs, ok, err := r.Settings()
		if err != nil || !ok || !reflect.DeepEqual(normSettings(gs), normSettings(set)) {
			t.Fatalf("settings: %+v %v %v, want %+v", gs, ok, err, set)
		}
		gk, ok, _ := r.Keys()
		if !ok || gk.PublicKey != keys.PublicKey || gk.PrivateKey != keys.PrivateKey || gk.Source != keys.Source || !sameTimes(gk.CreatedAt, keys.CreatedAt) {
			t.Fatalf("keys differ")
		}
		ps, _ := r.Projects()
		if len(ps) != 1 || ps[0] != proj {
			t.Fatalf("projects %+v, want %+v", ps, proj)
		}
		ss, _ := r.Subscriptions()
		if len(ss) != 1 || ss[0].Endpoint != sub.Endpoint || ss[0].Keys != sub.Keys || ss[0].DeviceID != sub.DeviceID ||
			!sameTimes(ss[0].CreatedAt, sub.CreatedAt) || !sameTimes(ss[0].LastOKAt, sub.LastOKAt) {
			t.Fatalf("subscriptions %+v, want %+v", ss, sub)
		}
		gn, _ := r.Notified()
		if !reflect.DeepEqual(gn, not) && !(len(gn) == 0 && len(not) == 0) {
			t.Fatalf("notified %v, want %v", gn, not)
		}
		h, _ := r.History(10)
		if len(h) != 1 || h[0].ID != rec.ID || h[0].FinalState != rec.FinalState || !sameTimes(h[0].EndedAt, rec.EndedAt) || h[0].Folder != rec.Folder {
			t.Fatalf("history %+v, want %+v", h, rec)
		}
	})
}

func normSettings(s api.Settings) api.Settings {
	if len(s.TrustedTags) == 0 {
		s.TrustedTags = nil
	}
	return s
}

// D4: after any sequence of appends and reloads, History returns the newest
// min(n, limit) records, newest first.
func TestPropHistoryModel(t *testing.T) {
	base := tmp(t)
	rapid.Check(t, func(t *rapid.T) {
		limit := rapid.IntRange(1, 6).Draw(t, "limit")
		dir, _ := os.MkdirTemp(base, "h")
		s := open(t, dir)
		s.SetMaxHistory(limit)
		var model []string
		n := 0
		for _, appendOp := range testgen.HistoryOps(limit).Draw(t, "ops") {
			if appendOp {
				n++
				id := testgen.ProjectID().Draw(t, "id")
				if err := s.AppendHistory(api.SessionRecord{ID: id, FinalState: "exited", EndedAt: testgen.Clock().Add(time.Duration(n) * time.Second)}); err != nil {
					t.Fatal(err)
				}
				model = append(model, id)
			} else {
				s = open(t, dir)
				s.SetMaxHistory(limit)
			}
			want := slices.Clone(model)
			if len(want) > limit {
				want = want[len(want)-limit:]
			}
			slices.Reverse(want)
			got, err := s.History(limit + 5)
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]string, len(got))
			for i, r := range got {
				ids[i] = r.ID
			}
			if !slices.Equal(ids, want) && !(len(ids) == 0 && len(want) == 0) {
				t.Fatalf("history %v, want %v", ids, want)
			}
		}
	})
}

// D21: PUT of a project or subscription twice gives the same stored state as once.
// D4 at the real limit: 1999, 2000, 2001 and 4500 appends keep the newest 2000.
func TestHistoryAtRealLimit(t *testing.T) {
	for _, n := range []int{1999, 2000, 2001, 4500} {
		s, _ := store.Open(tmp(t))
		for i := range n {
			s.AppendHistory(api.SessionRecord{ID: strconv.Itoa(i), FinalState: "exited"})
		}
		s, _ = store.Open(s.Dir())
		h, err := s.History(api.MaxHistory + 10)
		want := min(n, api.MaxHistory)
		if err != nil || len(h) != want || h[0].ID != strconv.Itoa(n-1) || h[len(h)-1].ID != strconv.Itoa(n-want) {
			t.Fatalf("%d appends: %d records (%v), first %s", n, len(h), err, h[0].ID)
		}
	}
}

func TestPropIdempotentWrites(t *testing.T) {
	base := tmp(t)
	rapid.Check(t, func(t *rapid.T) {
		d1, _ := os.MkdirTemp(base, "a")
		d2, _ := os.MkdirTemp(base, "b")
		a, b := open(t, d1), open(t, d2)
		for _, p := range rapid.SliceOfN(testgen.Project(), 0, 4).Draw(t, "existing") {
			a.PutProject(p)
			b.PutProject(p)
		}
		p := testgen.Project().Draw(t, "p")
		sub := testgen.Subscription().Draw(t, "sub")
		a.PutProject(p)
		b.PutProject(p)
		b.PutProject(p)
		a.PutSubscription(sub)
		b.PutSubscription(sub)
		b.PutSubscription(sub)
		pa, _ := a.Projects()
		pb, _ := b.Projects()
		sa, _ := a.Subscriptions()
		sb, _ := b.Subscriptions()
		same := len(sa) == len(sb)
		for i := 0; same && i < len(sa); i++ {
			same = sa[i].DeviceID == sb[i].DeviceID && sa[i].Endpoint == sb[i].Endpoint && sa[i].Keys == sb[i].Keys
		}
		if !reflect.DeepEqual(pa, pb) || !same {
			t.Fatalf("twice differs from once: %v vs %v; %d vs %d subscriptions", pa, pb, len(sa), len(sb))
		}
	})
}

func TestDeleteAndClear(t *testing.T) {
	s, _ := store.Open(tmp(t))
	s.PutProject(api.Project{ID: "abcde23456", Name: "x", Path: "/x"})
	if ok, _ := s.DeleteProject("abcde23456"); !ok {
		t.Fatal("not deleted")
	}
	if ok, _ := s.DeleteProject("abcde23456"); ok {
		t.Fatal("deleted twice")
	}
	s.PutSubscription(api.Subscription{DeviceID: "d1", Endpoint: "https://x"})
	s.ClearSubscriptions()
	if v, _ := s.Subscriptions(); len(v) != 0 {
		t.Fatalf("%v", v)
	}
	if _, ok, err := s.Settings(); ok || err != nil {
		t.Fatalf("settings on an empty store: %v %v", ok, err)
	}
}

func TestTornHistoryLine(t *testing.T) {
	dir := tmp(t)
	s, _ := store.Open(dir)
	s.AppendHistory(api.SessionRecord{ID: "aaaaaaaaaa", FinalState: "exited"})
	f, _ := os.OpenFile(dir+"/history.jsonl", os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"id":"bbbbbbbbbb","fin`)
	f.Close()
	s, _ = store.Open(dir)
	h, err := s.History(10)
	if err != nil || len(h) != 1 || h[0].ID != "aaaaaaaaaa" {
		t.Fatalf("%v %v", h, err)
	}
}

func TestFileModes(t *testing.T) {
	dir := tmp(t)
	s, _ := store.Open(dir)
	s.PutKeys(api.PushKeys{PublicKey: "p", PrivateKey: "k"})
	fi, _ := os.Stat(dir + "/push-keys.json")
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("push key file mode %v", fi.Mode())
	}
}
