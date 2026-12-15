package console

import (
	"testing"
	"time"
)

func TestKeyScopeAndRevoke(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key, err := s.Issue(Key{Label: "test", Scope: "images"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Authorize(key, "chat"); err == nil {
		t.Fatal("image key accepted for chat")
	}
	id, err := s.Authorize(key, "images")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Revoke(id); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Authorize(key, "images"); err == nil {
		t.Fatal("revoked key accepted")
	}
}

func TestBalanceIsAccountWide(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, balance := range []float64{22, 19, 19, 200, 199} {
		if err := s.RecordBalance("a", time.Unix(int64(i), 0).String(), balance); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Record(Deployment{ID: "run1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Usage("a", "run1", 4, 10, time.Second, false); err != nil {
		t.Fatal(err)
	}
	data, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if data["daily"].([]map[string]any)[0]["cu"] != float64(4) {
		t.Fatal(data)
	}
}
