package store

import "testing"

// UpdateKVIf applies only while the condition key still holds its value:
// after another writer deletes or replaces it, nothing changes.
func TestUpdateKVIf(t *testing.T) {
	s := newStore(t)
	noErr(t, s.Set(ctx, "cond", "live"))
	noErr(t, s.Set(ctx, "gone", "old"))
	applied, err := s.UpdateKVIf(ctx, "cond", "live", map[string]string{"owner": "1"}, []string{"gone"})
	noErr(t, err)
	if !applied {
		t.Fatal("matching condition was not applied")
	}
	if v, ok, _ := s.Get(ctx, "owner"); !ok || v != "1" {
		t.Fatalf("owner = %q, %v", v, ok)
	}
	// The revocation lands first: condition key deleted.
	noErr(t, s.Delete(ctx, "cond"))
	noErr(t, s.Delete(ctx, "owner"))
	applied, err = s.UpdateKVIf(ctx, "cond", "live", map[string]string{"owner": "1"}, nil)
	noErr(t, err)
	if applied {
		t.Fatal("stale condition was applied after the key was deleted")
	}
	if _, ok, _ := s.Get(ctx, "owner"); ok {
		t.Fatal("owner resurrected after revocation")
	}
	// Replaced condition value (a rotation) also refuses.
	noErr(t, s.Set(ctx, "cond", "rotated"))
	applied, err = s.UpdateKVIf(ctx, "cond", "live", map[string]string{"owner": "1"}, nil)
	noErr(t, err)
	if applied {
		t.Fatal("stale condition was applied after the key was rotated")
	}
}
