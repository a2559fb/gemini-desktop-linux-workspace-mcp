package gitview

import (
	"fmt"
	"strconv"
	"strings"
)

type lineOp struct {
	kind byte // ' ', '-', '+'
	line string
}

func splitLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	s := string(data)
	var lines []string
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			lines = append(lines, s)
			break
		}
		lines = append(lines, s[:i+1])
		s = s[i+1:]
	}
	return lines
}

// diffLines computes a shortest edit script using Myers' algorithm. For very
// large edit distances it degrades to a bounded whole-file replacement.
func diffLines(a, b []string) []lineOp {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil
	}
	max := n + m
	offset := max
	if max > 40000 {
		return replaceAll(a, b)
	}
	v := make([]int, 2*max+2)
	v[offset+1] = 0
	trace := make([][]int, 0, 64)
	trace = append(trace, append([]int(nil), v...))
	finalD := -1
	for d := 0; d <= max; d++ {
		// Bound memory used by the trace (~64 MiB).
		if int64(d)*int64(len(v))*8 > 64<<20 {
			return replaceAll(a, b)
		}
		for k := -d; k <= d; k += 2 {
			idx := k + offset
			var x int
			if k == -d || (k != d && v[idx-1] < v[idx+1]) {
				x = v[idx+1]
			} else {
				x = v[idx-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[idx] = x
			if x >= n && y >= m {
				finalD = d
				break
			}
		}
		trace = append(trace, append([]int(nil), v...))
		if finalD >= 0 {
			break
		}
	}
	if finalD < 0 {
		return replaceAll(a, b)
	}
	// Backtrack. trace[d] is V after iteration d-1 (trace[0] is initial V).
	x, y := n, m
	var rev []lineOp
	for d := finalD; d > 0; d-- {
		prevV := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && prevV[offset+k-1] < prevV[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prevV[offset+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			rev = append(rev, lineOp{kind: ' ', line: a[x-1]})
			x--
			y--
		}
		if x == prevX {
			rev = append(rev, lineOp{kind: '+', line: b[y-1]})
			y--
		} else {
			rev = append(rev, lineOp{kind: '-', line: a[x-1]})
			x--
		}
	}
	for x > 0 && y > 0 {
		rev = append(rev, lineOp{kind: ' ', line: a[x-1]})
		x--
		y--
	}
	// Reverse.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

func replaceAll(a, b []string) []lineOp {
	ops := make([]lineOp, 0, len(a)+len(b))
	for _, l := range a {
		ops = append(ops, lineOp{kind: '-', line: l})
	}
	for _, l := range b {
		ops = append(ops, lineOp{kind: '+', line: l})
	}
	return ops
}

func quoteHeaderName(name string) string {
	if name == "" {
		return "/dev/null"
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' {
			return strconv.Quote(name)
		}
	}
	return name
}

func emitLine(sb *strings.Builder, prefix byte, line string) {
	sb.WriteByte(prefix)
	if strings.HasSuffix(line, "\n") {
		sb.WriteString(line)
		return
	}
	sb.WriteString(line)
	sb.WriteString("\n\\ No newline at end of file\n")
}

// UnifiedDiff renders a bounded unified diff between oldData and newData.
// Names are displayed as a/<oldName> and b/<newName>, or /dev/null for empty
// names. context is the number of context lines (default 3).
func UnifiedDiff(oldName, newName string, oldData, newData []byte, context int) string {
	if context < 0 {
		context = 3
	}
	if oldName == "" {
		oldName = "/dev/null"
	} else {
		oldName = "a/" + oldName
	}
	if newName == "" {
		newName = "/dev/null"
	} else {
		newName = "b/" + newName
	}
	a := splitLines(oldData)
	b := splitLines(newData)
	if len(a) == len(b) && string(oldData) == string(newData) {
		return ""
	}
	ops := diffLines(a, b)
	if len(ops) == 0 {
		return ""
	}
	keep := make([]bool, len(ops))
	change := false
	for i, op := range ops {
		if op.kind != ' ' {
			change = true
			lo := i - context
			if lo < 0 {
				lo = 0
			}
			hi := i + context
			if hi >= len(ops) {
				hi = len(ops) - 1
			}
			for j := lo; j <= hi; j++ {
				keep[j] = true
			}
		}
	}
	if !change {
		return ""
	}
	oldPos := make([]int, len(ops)+1)
	newPos := make([]int, len(ops)+1)
	ol, nl := 1, 1
	for i, op := range ops {
		oldPos[i] = ol
		newPos[i] = nl
		switch op.kind {
		case ' ':
			ol++
			nl++
		case '-':
			ol++
		case '+':
			nl++
		}
	}
	oldPos[len(ops)] = ol
	newPos[len(ops)] = nl

	var sb strings.Builder
	sb.WriteString("--- " + quoteHeaderName(oldName) + "\n")
	sb.WriteString("+++ " + quoteHeaderName(newName) + "\n")
	i := 0
	for i < len(ops) {
		for i < len(ops) && !keep[i] {
			i++
		}
		if i >= len(ops) {
			break
		}
		start := i
		for i < len(ops) && keep[i] {
			i++
		}
		end := i
		oldCount, newCount := 0, 0
		for j := start; j < end; j++ {
			switch ops[j].kind {
			case ' ':
				oldCount++
				newCount++
			case '-':
				oldCount++
			case '+':
				newCount++
			}
		}
		oldStart := oldPos[start]
		newStart := newPos[start]
		if oldCount == 0 {
			oldStart = oldPos[start] - 1
			if oldStart < 0 {
				oldStart = 0
			}
		}
		if newCount == 0 {
			newStart = newPos[start] - 1
			if newStart < 0 {
				newStart = 0
			}
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for j := start; j < end; j++ {
			emitLine(&sb, ops[j].kind, ops[j].line)
		}
	}
	return sb.String()
}
