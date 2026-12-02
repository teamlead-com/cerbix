package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"testing"
)

func TestDeliveredTargetsHasAndAdd(t *testing.T) {
	var none DeliveredTargets
	if none.Has(TargetChannel, "c1") {
		t.Fatal("a nil set has a record")
	}
	d := DeliveredTargets{}
	if d.Has(TargetChannel, "c1") {
		t.Fatal("an empty set has a record")
	}
	d.Add(TargetChannel, "c1")
	d.Add(TargetChannel, "c1") // twice is once
	d.Add(TargetWebhook, "w1")
	if !d.Has(TargetChannel, "c1") || !d.Has(TargetWebhook, "w1") {
		t.Fatalf("added targets are missing: %v", d)
	}
	// The kind is part of the target: the same key under another kind is another target.
	if d.Has(TargetWebhook, "c1") || d.Has(TargetSubscriber, "w1") || d.Has(TargetChannel, "c2") {
		t.Fatalf("a target that was not added is present: %v", d)
	}
	if len(d[TargetChannel]) != 1 || len(d) != 2 {
		t.Fatalf("set = %v, want one channel and one webhook", d)
	}
}

func TestSubscriberTargetKeyIsTheHashOfTheAddressAsGiven(t *testing.T) {
	sum := sha256.Sum256([]byte("A@x.org"))
	if got, want := SubscriberTargetKey("A@x.org"), hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("key = %s, want %s", got, want)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(SubscriberTargetKey("a@x.org")) {
		t.Fatalf("key %q is not 64 lower-case hex digits", SubscriberTargetKey("a@x.org"))
	}
	// D2: not lower-cased and not trimmed — two spellings the subscriber list keeps apart are two
	// targets.
	if SubscriberTargetKey("A@x.org") == SubscriberTargetKey("a@x.org") {
		t.Fatal("two addresses differing by case share a key")
	}
	if SubscriberTargetKey(" a@x.org") == SubscriberTargetKey("a@x.org") {
		t.Fatal("the address was trimmed")
	}
	if SubscriberTargetKey("a@x.org") != SubscriberTargetKey("a@x.org") {
		t.Fatal("the key is not deterministic")
	}
}

type recorderStub struct{ id string }

func (recorderStub) Skip(DeliveryTargetKind, string) bool      { return false }
func (recorderStub) HasRecord(DeliveryTargetKind, string) bool { return false }
func (recorderStub) Accepted(DeliveryTargetKind, string)       {}
func (recorderStub) Failed(DeliveryTargetKind)                 {}
func (recorderStub) Held(DeliveryTargetKind, string) bool      { return false }
func (recorderStub) EarlierUnfinishedAddresses(DeliveryTargetKind) bool {
	return false
}

func TestDeliveryRecorderInContext(t *testing.T) {
	if r := DeliveryRecorderFrom(context.Background()); r != nil {
		t.Fatalf("a context without a recorder returned %v", r)
	}
	r := recorderStub{id: "attempt-1"}
	ctx := WithDeliveryRecorder(context.Background(), r)
	got := DeliveryRecorderFrom(ctx)
	if got == nil || got.(recorderStub).id != "attempt-1" {
		t.Fatalf("recorder = %v, want the one put in", got)
	}
	// A derived context carries it on; another key does not disturb it.
	type other struct{}
	derived, cancel := context.WithCancel(context.WithValue(ctx, other{}, 1))
	defer cancel()
	if DeliveryRecorderFrom(derived) == nil {
		t.Fatal("a derived context lost the recorder")
	}
}
