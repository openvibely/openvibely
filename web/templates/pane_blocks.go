package templates

import "strings"

// SplitPaneBlocks separates static scripts and styles in templ output without
// normalizing the intervening HTML. Startup extracts all blocks. Compatibility
// fragments only share large ones, retaining their original insertion order.
func SplitPaneBlocks(html string, minSize int) (parts, blocks []string) {
	start := 0
	for i := 0; i < len(html); i++ {
		if html[i] != '<' {
			continue
		}
		var end string
		switch {
		case strings.HasPrefix(html[i:], "<script"):
			end = "</script>"
		case strings.HasPrefix(html[i:], "<style"):
			end = "</style>"
		default:
			continue
		}
		n := strings.Index(html[i:], end)
		if n < 0 {
			break
		}
		n += len(end)
		if n >= minSize {
			parts = append(parts, html[start:i])
			blocks = append(blocks, html[i:i+n])
			start = i + n
		}
		i += n - 1
	}
	return append(parts, html[start:]), blocks
}
