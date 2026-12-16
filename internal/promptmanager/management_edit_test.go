package promptmanager

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestTenantPromptEditReferenceValidation(t *testing.T) {
	const ref = "@@@langfusePrompt:name=tenants/tenant-a/shared|label=production@@@"
	for _, test := range []struct {
		name, before, after string
		rejected            bool
	}{
		{"keep", "old " + ref, "new " + ref, false},
		{"remove", "old " + ref, "new", false},
		{"add", "old", "new " + ref, true},
		{"repeat", ref, ref + " " + ref, true},
		{"change", ref, "@@@langfusePrompt:name=tenants/tenant-b/shared|label=production@@@", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if rejected := addsPromptReference(test.before, test.after); rejected != test.rejected {
				t.Fatalf("reference rejected = %v, want %v", rejected, test.rejected)
			}
		})
	}
	current := json.RawMessage(`[{"role":"system","content":"@@@langfusePrompt:name=tenant-b/shared|label=production"},{"role":"user","content":"question"}]`)
	edit := json.RawMessage(`["@@@langfusePrompt:name=tenant-b/shared|label=production","@@@ question"]`)
	if _, _, err := editChatPromptBody(current, edit); !errors.Is(err, ErrPromptReferenceEdit) {
		t.Fatalf("cross-message reference completion: %v", err)
	}
}
