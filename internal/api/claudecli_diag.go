// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import "strings"

func init() { redactFuncs = append(redactFuncs, redactCLIWarnings) }

// redactCLIWarnings handles older slog.TextHandler service records in the
// diagnostic export. These writers placed private attributes last: the path
// refusal's path and OS reason, and the LLM warning's error (which may quote
// arbitrary CLI output). Keep the structured event metadata preceding them;
// don't try to recognize individual secrets inside the free text. TextHandler
// escapes embedded newlines, so each record ends at a physical newline.
func redactCLIWarnings(s string) string {
	const refusal = `msg="claude cli settings: refused the chosen CLI path"`
	const attempt = `msg="llm attempt failed"`
	const final = `msg="llm call failed"`
	if !strings.Contains(s, refusal) && !strings.Contains(s, attempt) && !strings.Contains(s, final) {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if strings.Contains(line, refusal) {
			if meta, _, ok := cutCLIWarningAttr(line, "path="); ok {
				lines[i] = meta + " path=<redacted>"
			}
			continue
		}
		meta, detail, ok := cutCLIWarningAttr(line, "error=")
		if !ok || (!strings.Contains(meta, attempt) && !strings.Contains(meta, final)) {
			continue
		}
		if strings.Contains(meta, " result=cli_") || strings.Contains(detail, "llm.cli.") || strings.Contains(detail, "Claude Code CLI") ||
			(strings.Contains(detail, "; stderr:") && (strings.Contains(detail, "the CLI") || strings.Contains(detail, "`claude"))) {
			lines[i] = meta + " error=<redacted>"
		}
	}
	return strings.Join(lines, "\n")
}

// A quoted provider name can contain spaces, equals signs and escaped
// quotes. Only a real field boundary starts the trailing private attribute.
func cutCLIWarningAttr(line, prefix string) (meta, value string, found bool) {
	quoted := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case ' ':
			if !quoted && strings.HasPrefix(line[i+1:], prefix) {
				return line[:i], line[i+1+len(prefix):], true
			}
		}
	}
	return line, "", false
}
