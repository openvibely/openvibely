package components

// Original constructor retained as a compatibility oracle for chunk boundaries.
func referenceDiffFileChunks(file DiffFile, view string) []DiffFile {
	chunks := make([]DiffFile, 0)
	current := file
	current.Hunks = nil
	rows, bytes := 0, 0
	flush := func() {
		if len(current.Hunks) > 0 {
			chunks = append(chunks, current)
			current.Hunks = nil
			rows, bytes = 0, 0
		}
	}
	for _, hunk := range file.Hunks {
		var units [][]DiffLine
		var pairs []SplitPair
		if view == "split" {
			pairs = buildSplitLines(hunk.Lines)
			for _, pair := range pairs {
				var lines []DiffLine
				if pair.Left.Type == "ctx" {
					lines = append(lines, pair.Left)
				} else {
					if pair.Left.Type != "empty" {
						lines = append(lines, pair.Left)
					}
					if pair.Right.Type != "empty" {
						lines = append(lines, pair.Right)
					}
				}
				units = append(units, lines)
			}
		} else {
			for _, line := range hunk.Lines {
				units = append(units, []DiffLine{line})
			}
		}
		part := DiffHunk{Header: hunk.Header}
		appendPart := func() {
			if len(part.Lines) > 0 {
				current.Hunks = append(current.Hunks, part)
				part = DiffHunk{Header: hunk.Header}
			}
		}
		for index, unit := range units {
			size := 0
			for _, line := range unit {
				size += len(line.Content)
			}
			if rows >= diffChunkRows || (bytes+size > 64*1024 && rows > 0) {
				appendPart()
				flush()
			}
			part.Lines = append(part.Lines, unit...)
			if view == "split" {
				part.SplitPairs = append(part.SplitPairs, pairs[index])
			}
			rows++
			bytes += size
		}
		appendPart()
	}
	flush()
	if len(chunks) == 0 {
		chunks = append(chunks, file)
	}
	return chunks
}
