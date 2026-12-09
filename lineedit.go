package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

var errAborted = errors.New("line aborted")
var errInterrupted = errors.New("turn interrupted — edit and resubmit")

// lineReader is a terminal line editor. Designed portably: understands the three
// wire formats that iTerm2 (Mac), Terminal.app (Mac), xterm/gnome-terminal
// (Linux), kitty (Linux), and Windows Terminal all use.
type lineReader struct {
	in       *bufio.Reader
	fd       int
	histFile string
	hist     []string
	termW    int    // terminal width (cols); 0 if unknown
	curRow   int    // screen row (0 = top of the editor block) the cursor was left on after the last render
	drawn    int    // how many screen rows the last render drew (incl. any scroll indicator)
	winStart int    // first buffer row shown when the input is taller than the screen
	preload  string // set by interrupt recovery
}

func newLineReader(histFile string) *lineReader {
	lr := &lineReader{in: bufio.NewReader(os.Stdin), fd: int(os.Stdin.Fd()), histFile: histFile}
	if w, _, err := term.GetSize(lr.fd); err == nil && w > 0 {
		lr.termW = w
	}
	if b, err := os.ReadFile(histFile); err == nil {
		for _, ln := range strings.Split(string(b), "\n") {
			if ln = strings.TrimRight(ln, "\r"); ln != "" {
				lr.hist = append(lr.hist, ln)
			}
		}
	}
	return lr
}

func (lr *lineReader) saveHistory() {
	if lr.histFile == "" {
		return
	}
	f, err := os.Create(lr.histFile)
	if err != nil {
		return
	}
	defer f.Close()
	for _, h := range lr.hist {
		fmt.Fprintln(f, strings.ReplaceAll(h, "\n", " "))
	}
}

// visLen is the number of terminal cells a prompt occupies: runes outside ANSI
// CSI escapes (the confirm prompt carries colour codes that take no space).
func visLen(s string) int {
	n := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		if rs[i] == 27 && i+1 < len(rs) && rs[i+1] == '[' {
			i += 2
			for i < len(rs) && !(rs[i] >= 0x40 && rs[i] <= 0x7e) {
				i++
			}
			continue
		}
		n++
	}
	return n
}

// layout splits prompt+buf into visual rows. A row that fills the terminal width
// wraps eagerly (the next char starts a new row), matching how render positions
// the cursor. Tabs/control chars occupy one cell (render shows them as a space).
// Returns the rows (content only; row 0 is offset by promptW) and the cursor's
// row/col (col includes promptW on row 0).
func (lr *lineReader) layout(promptW int, buf []rune, cursor int) (rows [][]rune, curRow, curCol int) {
	rows = [][]rune{nil}
	col := promptW
	wrappedEmpty := false // current row was just opened by an eager wrap and is still empty
	for i := 0; i <= len(buf); i++ {
		if i == cursor {
			curRow, curCol = len(rows)-1, col
		}
		if i == len(buf) {
			break
		}
		ch := buf[i]
		if ch == '\n' {
			if wrappedEmpty { // the full row already moved us down; don't add a blank row
				wrappedEmpty = false
				continue
			}
			rows = append(rows, nil)
			col = 0
			continue
		}
		if ch < 32 {
			ch = ' '
		}
		rows[len(rows)-1] = append(rows[len(rows)-1], ch)
		col++
		wrappedEmpty = false
		if lr.termW > 0 && col >= lr.termW {
			rows = append(rows, nil)
			col = 0
			wrappedEmpty = true
		}
	}
	return
}

// render draws prompt + buffer and positions the cursor.
func (lr *lineReader) render(prompt string, buf []rune, cursor int) {
	lr.draw(prompt, buf, cursor, false)
}

// draw repaints the editor block. It never moves the cursor above the block it
// owns and never clears above it: the block is capped at (screen height - 1)
// rows, so cursor-up can't be clamped by the top of the screen (that clamp used
// to make the trailing ESC[J erase everything above the prompt on a tall paste).
// When the input is taller than the cap, a window around the cursor is shown with
// a one-line "more rows" indicator. final=true draws EVERY row (used on Enter, so
// the scrollback keeps the whole message and the screen scrolls naturally).
func (lr *lineReader) draw(prompt string, buf []rune, cursor int, final bool) {
	// The pane can be resized while the prompt is open (tmux split, window drag).
	w, h, e := term.GetSize(lr.fd)
	if e == nil && w > 0 {
		lr.termW = w
	}
	if e != nil || h <= 0 {
		h = 24
	}
	rows, curRow, curCol := lr.layout(visLen(prompt), buf, cursor)
	total := len(rows)

	maxRows := h - 1
	if maxRows < 1 {
		maxRows = 1
	}
	indicator := false
	content := total
	if !final && total > maxRows {
		content = maxRows
		if maxRows >= 2 {
			indicator = true
			content = maxRows - 1
		}
	}
	if final || total <= content {
		lr.winStart = 0
	} else {
		if curRow < lr.winStart {
			lr.winStart = curRow
		}
		if curRow >= lr.winStart+content {
			lr.winStart = curRow - content + 1
		}
		if lr.winStart > total-content {
			lr.winStart = total - content
		}
		if lr.winStart < 0 {
			lr.winStart = 0
		}
	}

	var sb strings.Builder
	sb.WriteString("\033[?25l") // hide cursor during the redraw
	up := lr.curRow
	if up > h-1 {
		up = h - 1
	}
	if up > 0 {
		fmt.Fprintf(&sb, "\033[%dA", up)
	}
	sb.WriteString("\r")

	// Build the screen lines: optional indicator, then the visible buffer rows.
	type line struct {
		text  string
		width int
	}
	var lines []line
	if indicator {
		ind := fmt.Sprintf("↑%d more rows above · ↓%d below", lr.winStart, total-lr.winStart-content)
		ir := []rune(ind)
		if lr.termW > 1 && len(ir) > lr.termW-1 {
			ir = ir[:lr.termW-1]
		}
		lines = append(lines, line{"\033[2m" + string(ir) + "\033[0m", len(ir)})
	}
	for r := lr.winStart; r < lr.winStart+content && r < total; r++ {
		txt := string(rows[r])
		wd := len(rows[r])
		if r == 0 {
			txt = prompt + txt
			wd += visLen(prompt)
		}
		lines = append(lines, line{txt, wd})
	}
	for i, ln := range lines {
		sb.WriteString(ln.text)
		// ESC[K in the deferred-wrap state (row exactly full) would erase the last
		// cell, so only clear-to-EOL on rows that don't fill the width.
		if lr.termW == 0 || ln.width < lr.termW {
			sb.WriteString("\033[K")
		}
		if i < len(lines)-1 {
			sb.WriteString("\r\n")
		}
	}
	// Erase leftover rows from a taller previous render — strictly BELOW the block.
	if left := lr.drawn - len(lines); left > 0 {
		for j := 0; j < left; j++ {
			sb.WriteString("\r\n\033[2K")
		}
		fmt.Fprintf(&sb, "\033[%dA", left)
	}

	last := len(lines) - 1
	curScreen := last
	if !final {
		curScreen = curRow - lr.winStart
		if indicator {
			curScreen++
		}
		if curScreen < 0 {
			curScreen = 0
		}
		if curScreen > last {
			curScreen = last
		}
		if d := last - curScreen; d > 0 {
			fmt.Fprintf(&sb, "\033[%dA", d)
		}
		sb.WriteString("\r")
		if curCol > 0 {
			fmt.Fprintf(&sb, "\033[%dC", curCol)
		}
	}
	lr.curRow = curScreen
	lr.drawn = len(lines)
	sb.WriteString("\033[?25h") // show cursor
	fmt.Fprint(os.Stdout, sb.String())
}

// toBottom parks the cursor on a fresh line below the editor block.
func (lr *lineReader) toBottom() {
	if d := lr.drawn - 1 - lr.curRow; d > 0 {
		fmt.Fprintf(os.Stdout, "\033[%dB", d)
	}
	fmt.Fprint(os.Stdout, "\r\n")
	lr.curRow, lr.drawn = 0, 0
}

// readEscSeq reads bytes after ESC. Returns the full sequence string.
func (lr *lineReader) readEscSeq() string {
	var sb strings.Builder
	for {
		b, err := lr.in.ReadByte()
		if err != nil {
			break
		}
		sb.WriteByte(b)
		if b == 0x7f || (b >= 0x40 && b <= 0x7e && b != '[' && b != 'O') {
			break
		}
		if b < 0x20 {
			break
		}
	}
	return sb.String()
}

// ── word helpers ──────────────────────────────────────────────────────────────

// readPaste reads characters after a bracketed paste start ([200~).
// Returns all characters up to (but not including) the [201~ terminator.
// This avoids rendering after every single character of a large paste.
func (lr *lineReader) readPaste() []rune {
	var out []rune
	for {
		r, _, err := lr.in.ReadRune()
		if err != nil {
			return out
		}
		if r == 27 {
			seq := lr.readEscSeq()
			if seq == "[201~" {
				return out
			}
			continue
		}
		switch {
		case r == '\r': // CRLF / lone CR from the pasted source -> one newline
			if next, err := lr.in.Peek(1); err == nil && len(next) == 1 && next[0] == '\n' {
				lr.in.ReadByte()
			}
			out = append(out, '\n')
		case r == '\t':
			out = append(out, '\t')
		case r < 32 && r != '\n':
			// drop other control chars; they would corrupt the redraw
		default:
			out = append(out, r)
		}
	}
}

// a word boundary is whitespace — space OR newline. Treating '\n' as a
// separator keeps word-motions and word-deletes sane in multi-line input
// (Ctrl+Backspace stops at the line above, it doesn't swallow the whole buffer).
func isWordSep(r rune) bool { return r == ' ' || r == '\n' || r == '\t' }

func wordLeftPos(buf []rune, pos int) int {
	for pos > 0 && isWordSep(buf[pos-1]) {
		pos--
	}
	for pos > 0 && !isWordSep(buf[pos-1]) {
		pos--
	}
	return pos
}

func wordRightPos(buf []rune, pos int) int {
	for pos < len(buf) && !isWordSep(buf[pos]) {
		pos++
	}
	for pos < len(buf) && isWordSep(buf[pos]) {
		pos++
	}
	return pos
}

func killWordBack(buf []rune, cursor int) ([]rune, int) {
	i := cursor
	for i > 0 && isWordSep(buf[i-1]) {
		i--
	}
	for i > 0 && !isWordSep(buf[i-1]) {
		i--
	}
	return append(buf[:i], buf[cursor:]...), i
}

func killWordForward(buf []rune, cursor int) ([]rune, int) {
	i := cursor
	for i < len(buf) && isWordSep(buf[i]) {
		i++
	}
	for i < len(buf) && !isWordSep(buf[i]) {
		i++
	}
	return append(buf[:cursor], buf[i:]...), cursor
}

// ── main loop ─────────────────────────────────────────────────────────────────

func (lr *lineReader) readLine(prompt string, record bool) (string, error) {
	old, err := term.MakeRaw(lr.fd)
	if err != nil {
		s, e := lr.in.ReadString('\n')
		return strings.TrimRight(s, "\r\n"), e
	}
	defer term.Restore(lr.fd, old)

	// Progressive enhancement: turn on the kitty keyboard protocol (flag 1,
	// "disambiguate"). THIS is the line that makes the CSI-u parser below
	// actually fire — without it a modern terminal keeps legacy encodings, so
	// Shift+Enter is an indistinguishable bare \r (submits instead of newline)
	// and Ctrl+Backspace is a plain 0x08. With it, those keys arrive as
	// unambiguous \x1b[13;2u / \x1b[127;5u. Terminals that don't speak the
	// protocol silently drop the escape and fall back to legacy — no harm.
	// Popped (LIFO, before Restore) so the terminal is left as we found it.
	fmt.Fprint(os.Stdout, "\033[>1u")

	// Enable bracketed paste so pasted text is wrapped in [200~...[201~.
	// This lets us batch-insert the whole paste with a single render instead of
	// processing each character individually (which would render once per char).
	fmt.Fprint(os.Stdout, "\033[?2004h")
	defer fmt.Fprint(os.Stdout, "\033[?2004l")

	defer fmt.Fprint(os.Stdout, "\033[<u")

	// Refresh terminal width (may have changed since startup)
	if w, _, e := term.GetSize(lr.fd); e == nil && w > 0 {
		lr.termW = w
	}

	buf := []rune(lr.preload)
	lr.preload = ""
	cursor := len(buf)
	lr.curRow, lr.drawn, lr.winStart = 0, 0, 0
	histIdx := len(lr.hist)
	var saved []rune

	lr.render(prompt, buf, cursor)

	for {
		r, _, err := lr.in.ReadRune()
		if err != nil {
			return "", err
		}

		switch r {

		case '\r': // Enter
			s := strings.TrimRight(string(buf), " ")
			if strings.HasSuffix(s, "\\") && len(s) > 0 {
				trail := len(buf) - len([]rune(s)) + 1
				buf = buf[:len(buf)-trail]
				buf = append(buf, '\n')
				cursor = len(buf)
				lr.render(prompt, buf, cursor)
				continue
			}
			// Redraw ALL rows once (the live view may be a window of a tall paste) so the
			// scrollback keeps the whole message, then drop to a fresh line below it.
			lr.draw(prompt, buf, cursor, true)
			lr.toBottom()
			line := string(buf)
			if record && strings.TrimSpace(line) != "" {
				lr.hist = append(lr.hist, line)
			}
			return line, nil

		case 3: // Ctrl+C
			lr.toBottom()
			return "", errAborted

		case 4: // Ctrl+D
			if len(buf) == 0 {
				lr.toBottom()
				return "", io.EOF
			}

		case '\n': // Ctrl+J
			buf = append(buf[:cursor], append([]rune{'\n'}, buf[cursor:]...)...)
			cursor++

		case 127: // Backspace — delete one char
			if cursor > 0 {
				buf = append(buf[:cursor-1], buf[cursor:]...)
				cursor--
			}

		case 8: // Ctrl+Backspace on terminals that lack the kitty protocol
			// (they send raw 0x08). Modern terminals send \x7f for plain
			// backspace, so 0x08 here means the ctrl-modified key: delete word.
			buf, cursor = killWordBack(buf, cursor)

		case 1: // Ctrl+A
			cursor = 0
		case 5: // Ctrl+E
			cursor = len(buf)
		case 21: // Ctrl+U
			buf = append([]rune{}, buf[cursor:]...)
			cursor = 0
		case 11: // Ctrl+K
			buf = buf[:cursor]
		case 23: // Ctrl+W
			buf, cursor = killWordBack(buf, cursor)

		case 27: // ESC
			seq := lr.readEscSeq()

			switch seq {
			case "[A":
				if histIdx == len(lr.hist) {
					saved = append([]rune{}, buf...)
				}
				if histIdx > 0 {
					histIdx--
					buf = []rune(lr.hist[histIdx])
					cursor = len(buf)
				}
			case "[B":
				if histIdx < len(lr.hist) {
					histIdx++
					if histIdx == len(lr.hist) {
						buf = append([]rune{}, saved...)
					} else {
						buf = []rune(lr.hist[histIdx])
					}
					cursor = len(buf)
				}
			case "[C":
				if cursor < len(buf) {
					cursor++
				}
			case "[D":
				if cursor > 0 {
					cursor--
				}
			case "[H", "[1~", "[7~", "OH", "[1;5H":
				cursor = 0
			case "[F", "[4~", "[8~", "OF", "[1;5F":
				cursor = len(buf)
			case "[3~":
				if cursor < len(buf) {
					buf = append(buf[:cursor], buf[cursor+1:]...)
				}
			case "b":
				cursor = wordLeftPos(buf, cursor)
			case "[1;3D", "[1;5D", "[1;4D", "[1;6D", "[5D":
				cursor = wordLeftPos(buf, cursor)
			case "[27;5;113~", "[27;3;113~":
				cursor = wordLeftPos(buf, cursor)
			case "f":
				cursor = wordRightPos(buf, cursor)
			case "[1;3C", "[1;5C", "[1;4C", "[1;6C", "[5C":
				cursor = wordRightPos(buf, cursor)
			case "[27;5;115~", "[27;3;115~":
				cursor = wordRightPos(buf, cursor)
			case "\x7f", "\x08":
				buf, cursor = killWordBack(buf, cursor)
			case "[127;5u", "[127;3u", "[8;127u", "[127;8u": // Ctrl/Alt+Backspace (kitty)
				buf, cursor = killWordBack(buf, cursor)
			case "[27;8;127~", "[27;5;127~", "[27;3;127~":
				buf, cursor = killWordBack(buf, cursor)
			case "[3;5~", "[3;3u": // Ctrl+Delete — delete word forward
				buf, cursor = killWordForward(buf, cursor)
			case "d":
				buf, cursor = killWordForward(buf, cursor)
			case "[27;2;13~", "[13;2u", "[13;3u", "[13;5u", "\r": // Shift/Alt/Ctrl+Enter → newline
				buf = append(buf[:cursor], append([]rune{'\n'}, buf[cursor:]...)...)
				cursor++

			case "[200~": // bracketed paste start — batch-insert everything at once
				pasted := lr.readPaste()
				if len(pasted) > 0 {
					buf = append(buf[:cursor], append(pasted, buf[cursor:]...)...)
					cursor += len(pasted)
				}
			}

		default:
			if r >= 32 {
				buf = append(buf[:cursor], append([]rune{r}, buf[cursor:]...)...)
				cursor++
			}
		}

		lr.render(prompt, buf, cursor)
	}
}
