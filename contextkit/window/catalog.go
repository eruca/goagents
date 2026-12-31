package window

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/eruca/goagents/contextkit"
)

const (
	// catalogShare bounds the catalog to this share of the budget, so a
	// small budget keeps conversation rather than listing what it dropped.
	catalogShare        = 0.1
	catalogSnippetRunes = 80
	catalogArgsRunes    = 60
	assumedRef          = "ctx:0000000000000000"
)

var unlistedPattern = regexp.MustCompile(`^- \((\d+) earlier entries not listed\)$`)

// catalogIndex parses the largest possible dropped prefix once. Each
// smaller candidate needs only its counts and its newest CatalogEntries.
type catalogIndex struct {
	previous, unlisted int
	assumeRefs         bool
	prefixes           []catalogPrefix
	entries            []catalogEntry
}

type catalogPrefix struct{ entries, images int }
type catalogEntry struct {
	text    string
	results []catalogResult
}
type catalogResult struct {
	index  int
	suffix string
}

func newCatalogIndex(previous, dropped []contextkit.Message, assumeRefs bool) *catalogIndex {
	c := &catalogIndex{
		assumeRefs: assumeRefs,
		prefixes:   make([]catalogPrefix, len(dropped)+1),
	}
	images := 0
	for _, msg := range previous {
		c.previous += summaryCount(msg, droppedTotalKey, omittedPattern)
		images += summaryCount(msg, droppedImagesKey, imagesPattern)
		earlier, more := catalogEntries(msg.Content)
		for _, entry := range earlier {
			c.entries = append(c.entries, catalogEntry{text: entry})
		}
		c.unlisted += more
	}
	c.prefixes[0] = catalogPrefix{len(c.entries), images}
	calls := map[string]int{}
	for i, msg := range dropped {
		switch msg.Role {
		case contextkit.RoleUser, contextkit.RoleAssistant:
			if text := snippet(msg.Content, catalogSnippetRunes); text != "" {
				entry := fmt.Sprintf("- %s: %q", msg.Role, text) + refSuffix(msg, assumeRefs)
				c.entries = append(c.entries, catalogEntry{text: entry})
			}
			for _, call := range msg.ToolCalls {
				entry := "- " + call.Name
				if args := snippet(call.Arguments, catalogArgsRunes); args != "" && args != "{}" {
					entry += " " + args
				}
				if call.ID != "" {
					calls[call.ID] = len(c.entries)
				}
				c.entries = append(c.entries, catalogEntry{text: entry})
			}
		case contextkit.RoleTool:
			suffix := fmt.Sprintf(" → %d chars", resultChars(msg)) + refSuffix(msg, assumeRefs)
			// A provider may reuse an ID in another turn. Bind the reply to
			// the nearest preceding call before recording the next one.
			if entry, ok := calls[msg.ToolCallID]; ok {
				item := &c.entries[entry]
				item.results = append(item.results, catalogResult{i, suffix})
			} else {
				name := msg.ToolName
				if name == "" {
					name = "tool"
				}
				c.entries = append(c.entries, catalogEntry{text: "- " + name + " result" + suffix})
			}
		}
		images += len(msg.Images)
		c.prefixes[i+1] = catalogPrefix{len(c.entries), images}
	}
	return c
}

func (c *catalogIndex) render(count, limit int, fits func(string) bool) string {
	end := c.prefixes[count].entries
	start := max(0, end-limit)
	unlisted := c.unlisted + start
	entries := make([]string, 0, end-start)
	for _, item := range c.entries[start:end] {
		entry := item.text
		// A call ID may recur across turns. Only use the last result in
		// this candidate prefix, never a later result the window still keeps.
		if results := item.results; len(results) > 0 {
			next := sort.Search(len(results), func(i int) bool { return results[i].index >= count })
			if next > 0 {
				entry += results[next-1].suffix
			}
		}
		entries = append(entries, entry)
	}
	for len(entries) > 0 {
		if rendered := renderCatalog(entries, unlisted, c.assumeRefs); fits(rendered) {
			return rendered
		}
		entries = entries[1:]
		unlisted++
	}
	return ""
}

func renderCatalog(entries []string, unlisted int, assumeRefs bool) string {
	header := catalogHeader + "):"
	if assumeRefs || hasRef(entries) {
		header = catalogHeader + "; read a ref to see it again):"
	}
	lines := []string{header}
	if unlisted > 0 {
		lines = append(lines, fmt.Sprintf("- (%d earlier entries not listed)", unlisted))
	}
	return strings.Join(append(lines, entries...), "\n")
}

// catalogEntries reads back the entries a summary's catalog lists and the
// count of those it left out.
func catalogEntries(content string) ([]string, int) {
	index := strings.Index(content, catalogHeader)
	if index < 0 {
		return nil, 0
	}
	var entries []string
	unlisted := 0
	for _, line := range strings.Split(content[index:], "\n")[1:] {
		if match := unlistedPattern.FindStringSubmatch(line); match != nil {
			n, _ := strconv.Atoi(match[1])
			unlisted += n
			continue
		}
		if !strings.HasPrefix(line, "- ") {
			break
		}
		entries = append(entries, line)
	}
	return entries, unlisted
}

func refSuffix(msg contextkit.Message, assumeRefs bool) string {
	switch {
	case msg.Ref != "":
		return " ref=" + msg.Ref
	case assumeRefs:
		return " ref=" + assumedRef
	default:
		return ""
	}
}

func hasRef(entries []string) bool {
	for _, entry := range entries {
		if strings.Contains(entry, " ref=") {
			return true
		}
	}
	return false
}

func resultChars(msg contextkit.Message) int {
	switch n := msg.Metadata["contextkit.tool_original_chars"].(type) {
	case int:
		return n
	case float64:
		return int(n)
	}
	return len([]rune(msg.Content))
}

// snippet is text on one line, cut to limit runes.
func snippet(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}
