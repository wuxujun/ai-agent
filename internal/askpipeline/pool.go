package askpipeline

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const maxSnippetBytes = 2000

type evidencePool struct {
	items   []Evidence
	keys    map[string]bool
	dropped map[string]bool
	next    int
}

func newEvidencePool() *evidencePool {
	return &evidencePool{keys: map[string]bool{}, dropped: map[string]bool{}}
}

func evidenceKey(ev Evidence) string {
	ref := strings.TrimSpace(ev.URI)
	if ref == "" {
		ref = strings.TrimSpace(ev.ID)
	}
	if ref == "" {
		sum := sha256.Sum256([]byte(ev.Title + "\x00" + ev.Snippet))
		ref = hex.EncodeToString(sum[:8])
	}
	return ev.Source + "|" + ref
}

// add assigns labels to unseen items and returns only the new ones.
func (p *evidencePool) add(items []Evidence) []Evidence {
	var added []Evidence
	for _, ev := range items {
		if strings.TrimSpace(ev.Snippet) == "" && strings.TrimSpace(ev.Title) == "" {
			continue
		}
		key := evidenceKey(ev)
		if p.keys[key] {
			continue
		}
		p.keys[key] = true
		p.next++
		ev.Label = fmt.Sprintf("E%d", p.next)
		ev.Snippet = truncateBytes(ev.Snippet, maxSnippetBytes)
		p.items = append(p.items, ev)
		added = append(added, ev)
	}
	return added
}

// expand replaces the snippet of label with fuller text, bounded by limit.
func (p *evidencePool) expand(label, text string, limit int) bool {
	for i := range p.items {
		if p.items[i].Label == label {
			p.items[i].Snippet = truncateBytes(text, limit)
			p.items[i].Expanded = true
			return true
		}
	}
	return false
}

func (p *evidencePool) drop(labels []string) {
	for _, label := range labels {
		p.dropped[strings.ToUpper(strings.TrimSpace(label))] = true
	}
}

func (p *evidencePool) active() int {
	n := 0
	for _, ev := range p.items {
		if !p.dropped[ev.Label] {
			n++
		}
	}
	return n
}

// top returns the best active items within the item and byte budgets.
func (p *evidencePool) top(opts Options) []Evidence {
	active := make([]Evidence, 0, len(p.items))
	for _, ev := range p.items {
		if !p.dropped[ev.Label] {
			active = append(active, ev)
		}
	}
	sort.SliceStable(active, func(i, j int) bool { return active[i].Score > active[j].Score })
	out := make([]Evidence, 0, opts.FinalTopK)
	used := 0
	for _, ev := range active {
		if len(out) >= opts.FinalTopK {
			break
		}
		size := len(ev.Snippet) + len(ev.Title) + len(ev.URI) + 32
		if used+size > opts.MaxEvidenceBytes {
			if len(out) > 0 {
				break
			}
			ev.Snippet = truncateBytes(ev.Snippet, opts.MaxEvidenceBytes-len(ev.Title)-len(ev.URI)-32)
			size = opts.MaxEvidenceBytes
		}
		used += size
		out = append(out, ev)
	}
	return out
}

func truncateBytes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func normalizeQuery(s string) string { return strings.ToLower(oneLine(s)) }

// cleanList trims, de-duplicates and bounds model-produced string lists.
func cleanList(items []string, maxItems, maxRunes int) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = truncateRunes(oneLine(item), maxRunes)
		key := strings.ToLower(item)
		if item == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item)
		if len(out) >= maxItems {
			break
		}
	}
	return out
}
