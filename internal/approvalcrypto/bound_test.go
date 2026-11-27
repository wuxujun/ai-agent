package approvalcrypto

import (
	"bytes"
	"errors"
	"testing"
)

func testCodec(t *testing.T) *Codec {
	t.Helper()
	c, err := New(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestBoundPayloadCannotBeReplayedAcrossTasks(t *testing.T) {
	c := testCodec(t)
	a := Binding{Purpose: "approval_request", TenantID: "t1", TaskID: "task-A", ApprovalID: "ap-1"}
	ct, err := c.EncryptBound([]byte(`{"approved":true}`), a)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Binding){
		func(b *Binding) { b.TaskID = "task-B" },
		func(b *Binding) { b.TenantID = "t2" },
		func(b *Binding) { b.ApprovalID = "ap-2" },
		func(b *Binding) { b.Purpose = "approval_decision" },
	} {
		b := a
		mutate(&b)
		if _, err := c.DecryptBound(ct, b, false); err == nil {
			t.Fatalf("payload replayed with binding %+v must fail", b)
		}
	}
	res, err := c.DecryptBound(ct, a, false)
	if err != nil || res.Legacy || string(res.Plaintext) != `{"approved":true}` {
		t.Fatalf("expected v3 success, got %v legacy=%v", err, res.Legacy)
	}
}

func TestBoundHeaderTamperingFails(t *testing.T) {
	c := testCodec(t)
	a := Binding{Purpose: "p", TenantID: "t", TaskID: "k", ApprovalID: "a"}
	ct, _ := c.EncryptBound([]byte("x"), a)
	ct[len(ct)-1] ^= 1
	if _, err := c.DecryptBound(ct, a, false); err == nil {
		t.Fatal("tampered ciphertext must fail")
	}
}

func TestAADIsLengthPrefixed(t *testing.T) {
	h := []byte{payloadVersionV3}
	x := buildAAD(h, Binding{"p", "ab", "c", "d"})
	y := buildAAD(h, Binding{"p", "a", "bc", "d"})
	if bytes.Equal(x, y) {
		t.Fatal("ambiguous AAD encoding")
	}
}

func TestLegacyPayloadHandling(t *testing.T) {
	c := testCodec(t)
	old, _ := c.Encrypt([]byte("x"))
	b := Binding{"p", "t", "k", "a"}
	if _, err := c.DecryptBound(old, b, false); !errors.Is(err, ErrLegacyPayloadDisabled) {
		t.Fatalf("got %v", err)
	}
	res, err := c.DecryptBound(old, b, true)
	if err != nil || !res.Legacy || string(res.Plaintext) != "x" {
		t.Fatalf("legacy read failed: %v %+v", err, res)
	}
}

func TestEmptyBindingRejected(t *testing.T) {
	c := testCodec(t)
	if _, err := c.EncryptBound([]byte("x"), Binding{}); err == nil {
		t.Fatal("empty binding must be rejected")
	}
}
