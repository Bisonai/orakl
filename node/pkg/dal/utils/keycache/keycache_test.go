package keycache

import (
	"fmt"
	"testing"
	"time"
)

func TestInvalidKeys(t *testing.T) {
	c := NewAPIKeyCache(time.Hour)
	if c.IsInvalid("bad") {
		t.Fatal("unknown key reported invalid")
	}
	c.SetInvalid("bad")
	if !c.IsInvalid("bad") {
		t.Fatal("rejected key not remembered")
	}

	// expired entries no longer count and are purged by Cleanup
	c.invalid["old"] = time.Now().Add(-time.Second)
	if c.IsInvalid("old") {
		t.Fatal("expired key still invalid")
	}
	c.Cleanup()
	if _, ok := c.invalid["old"]; ok {
		t.Fatal("expired key not cleaned up")
	}
}

func TestInvalidKeysBounded(t *testing.T) {
	c := NewAPIKeyCache(time.Hour)
	for i := 0; i < MaxInvalid; i++ {
		c.SetInvalid(fmt.Sprintf("k%d", i))
	}
	c.SetInvalid("overflow")
	if c.IsInvalid("overflow") {
		t.Fatal("cache grew past MaxInvalid")
	}
	if len(c.invalid) != MaxInvalid {
		t.Fatalf("size %d, want %d", len(c.invalid), MaxInvalid)
	}

	// when full, expired entries make room
	c.invalid["k0"] = time.Now().Add(-time.Second)
	c.SetInvalid("overflow")
	if !c.IsInvalid("overflow") {
		t.Fatal("expired entry not evicted for a new key")
	}
}
