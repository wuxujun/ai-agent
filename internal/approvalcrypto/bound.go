package approvalcrypto

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const payloadVersionV3 byte = 3

const aadDomain = "ai-agent/approvalcrypto/v3\x00"

const (
	PurposeApprovalAction            = "approval_action"
	PurposeApprovalResolution        = "approval_resolution"
	PurposeApprovalRejectionOverride = "approval_rejection_override"
)

var (
	// ErrLegacyPayloadDisabled is returned when a v1/v2 payload is read while
	// legacy decoding has been switched off after migration.
	ErrLegacyPayloadDisabled = errors.New("legacy approval payload format is disabled")
	errAuthFailed            = errors.New("decrypt approval payload: authentication failed")
)

// Binding ties a sealed payload to the record that stores it. Values MUST come
// from trusted storage columns (primary/foreign keys), never from the payload
// or the request body, otherwise an attacker could forge both.
type Binding struct {
	Purpose    string
	TenantID   string
	TaskID     string
	ApprovalID string
}

func (b Binding) validate() error {
	fields := [...]struct{ name, value string }{
		{"purpose", b.Purpose}, {"tenant_id", b.TenantID},
		{"task_id", b.TaskID}, {"approval_id", b.ApprovalID},
	}
	for _, f := range fields {
		if f.value == "" {
			return fmt.Errorf("approval binding %s must not be empty", f.name)
		}
		if len(f.value) > 512 {
			return fmt.Errorf("approval binding %s is too long", f.name)
		}
	}
	return nil
}

// buildAAD uses length-prefixed fields so {"ab","c"} and {"a","bc"} differ.
// The header (version + key ID) is authenticated as well.
func buildAAD(header []byte, b Binding) []byte {
	fields := [...]string{b.Purpose, b.TenantID, b.TaskID, b.ApprovalID}
	size := len(aadDomain) + len(header)
	for _, f := range fields {
		size += 4 + len(f)
	}
	out := make([]byte, 0, size)
	out = append(out, aadDomain...)
	out = append(out, header...)
	var l [4]byte
	for _, f := range fields {
		binary.BigEndian.PutUint32(l[:], uint32(len(f)))
		out = append(out, l[:]...)
		out = append(out, f...)
	}
	return out
}

// EncryptBound seals plaintext as [0x03][keyID 8B][nonce][ciphertext+tag]
// with AAD = domain | header | binding.
func (c *Codec) EncryptBound(plaintext []byte, b Binding) ([]byte, error) {
	if c == nil || c.primary == nil {
		return nil, errors.New("approval encryption codec is not configured")
	}
	if err := b.validate(); err != nil {
		return nil, err
	}
	nonce := make([]byte, c.primary.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate approval nonce: %w", err)
	}
	header := make([]byte, 0, 1+keyIDSize)
	header = append(header, payloadVersionV3)
	header = append(header, c.primaryID[:]...)

	out := make([]byte, 0, len(header)+len(nonce)+len(plaintext)+c.primary.Overhead())
	out = append(out, header...)
	out = append(out, nonce...)
	return c.primary.Seal(out, nonce, plaintext, buildAAD(header, b)), nil
}

// DecryptResult reports whether the payload used a legacy format; callers
// should re-seal legacy payloads with EncryptBound and write them back.
type DecryptResult struct {
	Plaintext []byte
	Legacy    bool
}

// DecryptBound opens a v3 payload for the given binding. v1/v2 payloads are
// accepted only when allowLegacy is true.
func (c *Codec) DecryptBound(payload []byte, b Binding, allowLegacy bool) (DecryptResult, error) {
	if c == nil || c.primary == nil {
		return DecryptResult{}, errors.New("approval encryption codec is not configured")
	}
	if err := b.validate(); err != nil {
		return DecryptResult{}, err
	}
	if len(payload) == 0 {
		return DecryptResult{}, errors.New("invalid approval payload format")
	}
	switch payload[0] {
	case payloadVersionV3:
		if len(payload) < 1+keyIDSize {
			return DecryptResult{}, errors.New("invalid approval payload format")
		}
		var id [keyIDSize]byte
		copy(id[:], payload[1:1+keyIDSize])
		aead := c.byID[id]
		if aead == nil {
			return DecryptResult{}, errAuthFailed
		}
		header := payload[:1+keyIDSize]
		nonceStart := 1 + keyIDSize
		nonceEnd := nonceStart + aead.NonceSize()
		if nonceEnd+aead.Overhead() > len(payload) {
			return DecryptResult{}, errors.New("invalid approval payload format")
		}
		pt, err := aead.Open(nil, payload[nonceStart:nonceEnd], payload[nonceEnd:], buildAAD(header, b))
		if err != nil {
			return DecryptResult{}, errAuthFailed
		}
		return DecryptResult{Plaintext: pt}, nil
	case payloadVersionV1, payloadVersionV2:
		if !allowLegacy {
			return DecryptResult{}, ErrLegacyPayloadDisabled
		}
		pt, err := c.Decrypt(payload)
		if err != nil {
			return DecryptResult{}, err
		}
		return DecryptResult{Plaintext: pt, Legacy: true}, nil
	default:
		return DecryptResult{}, errors.New("invalid approval payload format")
	}
}
