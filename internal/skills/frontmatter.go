package skills

import "strings"

// frontmatter is the supported, deliberately small YAML metadata subset.
// Descriptions support plain strings and the > and | block scalar forms.
type frontmatter struct {
	Name         string
	Description  string
	AllowedTools []string
}

func parseFrontmatter(content string) (frontmatter, bool) {
	block, ok := extractFrontmatterBlock(content)
	if !ok {
		return frontmatter{}, false
	}
	var fm frontmatter
	lines := strings.Split(block, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSuffix(lines[i], "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		key, val, found := strings.Cut(line, ":")
		if !found {
			return frontmatter{}, false
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "name":
			fm.Name = strings.Trim(val, `"'`)
		case "description":
			if val == ">" || val == "|" {
				var parts []string
				for i+1 < len(lines) {
					next := strings.TrimSuffix(lines[i+1], "\r")
					if strings.TrimSpace(next) != "" && !strings.HasPrefix(next, " ") && !strings.HasPrefix(next, "\t") {
						break
					}
					i++
					parts = append(parts, strings.TrimSpace(next))
				}
				if val == ">" {
					fm.Description = strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
				} else {
					fm.Description = strings.Trim(strings.Join(parts, "\n"), "\n")
				}
			} else {
				fm.Description = strings.Trim(val, `"'`)
			}
		case "allowed-tools", "allowed_tools":
			fm.AllowedTools = []string{}
			if val == "" {
				for i+1 < len(lines) {
					next := lines[i+1]
					trimmed := strings.TrimSpace(next)
					if trimmed == "" {
						i++
						continue
					}
					if !strings.HasPrefix(trimmed, "- ") {
						break
					}
					i++
					item := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
					if item == "" {
						return frontmatter{}, false
					}
					fm.AllowedTools = append(fm.AllowedTools, strings.Trim(item, `"'`))
				}
			} else {
				if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
					val = strings.TrimSpace(val[1 : len(val)-1])
					if val == "" {
						continue // "[]" => explicit empty allowlist
					}
				}
				for _, item := range strings.Split(val, ",") {
					item = strings.Trim(strings.TrimSpace(item), `"'`)
					if item == "" {
						return frontmatter{}, false
					}
					fm.AllowedTools = append(fm.AllowedTools, item)
				}
			}
		}
	}
	return fm, true
}

// splitFrontmatter accepts exact delimiter lines, an optional leading BOM and
// blank lines. A question mark is ordinary content, never a BOM substitute.
func splitFrontmatter(content string) (block, body string, ok bool) {
	s := strings.TrimPrefix(content, "\ufeff")
	s = strings.TrimLeft(s, "\r\n")
	first, rest, found := strings.Cut(s, "\n")
	if !found || strings.TrimSuffix(first, "\r") != "---" {
		return "", "", false
	}
	offset := 0
	for offset < len(rest) {
		line, _, hasNewline := strings.Cut(rest[offset:], "\n")
		if strings.TrimSuffix(line, "\r") == "---" {
			end := offset + len(line)
			if hasNewline {
				end++
			}
			return rest[:offset], strings.TrimLeft(rest[end:], "\r\n"), true
		}
		if !hasNewline {
			break
		}
		offset += len(line) + 1
	}
	return "", "", false
}
func extractFrontmatterBlock(content string) (string, bool) {
	block, _, ok := splitFrontmatter(content)
	return block, ok
}
func stripFrontmatter(content string) string {
	_, body, ok := splitFrontmatter(content)
	if !ok {
		return content
	}
	return body
}
