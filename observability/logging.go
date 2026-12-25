package observability

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Log formats for LogOptions.Format and Config.LogFormat.
const (
	LogFormatJSON = "json"
	LogFormatText = "text"
)

// LogFormatEnv overrides the log format chosen from the environment
// ("json" or "text").
const LogFormatEnv = "LOG_FORMAT"

// LogOptions configures NewLogHandler.
type LogOptions struct {
	// Format is LogFormatJSON or LogFormatText; anything else means JSON.
	Format string
	// Level is the minimum level; nil means slog.LevelInfo.
	Level slog.Leveler
	// AddSource adds the file:line of the log call.
	AddSource bool
	// KeepPII switches the e-mail and phone masking off. Only for local
	// debugging: Init and appkit honour it in development environments only.
	KeepPII bool
}

// NewLogHandler is the platform's log handler: JSON (or text) lines on w,
// with e-mail addresses and phone numbers masked by MaskPII unless
// opts.KeepPII is set. A record logged with a context gets that context's
// request_id, trace_id, span_id, tenant and user (see NewContextHandler).
func NewLogHandler(w io.Writer, opts LogOptions) slog.Handler {
	ho := &slog.HandlerOptions{Level: opts.Level, AddSource: opts.AddSource}
	var h slog.Handler
	if strings.EqualFold(strings.TrimSpace(opts.Format), LogFormatText) {
		h = slog.NewTextHandler(w, ho)
	} else {
		h = slog.NewJSONHandler(w, ho)
	}
	h = NewContextHandler(h)
	if opts.KeepPII {
		return h
	}
	return NewMaskingHandler(h)
}

// IsDevelopment reports whether an ENVIRONMENT value names a development
// setup ("dev", "development", "local", "test"). Everything else, the empty
// value included, is treated as production by the logging helpers.
func IsDevelopment(environment string) bool {
	switch strings.ToLower(strings.TrimSpace(environment)) {
	case "dev", "development", "local", "test":
		return true
	}
	return false
}

// LogFormatFor picks the log format: LOG_FORMAT when it is "json" or "text",
// otherwise text in development (see IsDevelopment) and JSON everywhere
// else, so a production pod never logs anything but JSON by accident.
func LogFormatFor(environment string) string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(LogFormatEnv))) {
	case LogFormatJSON:
		return LogFormatJSON
	case LogFormatText:
		return LogFormatText
	}
	if IsDevelopment(environment) {
		return LogFormatText
	}
	return LogFormatJSON
}

// NewMaskingHandler wraps next so that e-mail addresses and phone numbers
// are masked (MaskPII) before next sees them: in the message, in string
// attributes, in error attributes (their Error() text) and inside groups,
// including attributes added with Logger.With. Other values -- numbers,
// structs, maps -- reach next untouched, so log PII as a string or not at all.
// Wrapping a handler that already masks returns it unchanged.
func NewMaskingHandler(next slog.Handler) slog.Handler {
	if IsMaskingHandler(next) {
		return next
	}
	return &maskingHandler{next: next}
}

// IsMaskingHandler reports whether h is a handler made by NewMaskingHandler
// (or NewLogHandler without KeepPII), also under NewContextHandler.
func IsMaskingHandler(h slog.Handler) bool {
	if c, ok := h.(*contextHandler); ok {
		h = c.next
	}
	_, ok := h.(*maskingHandler)
	return ok
}

type maskingHandler struct {
	next slog.Handler
}

func (h *maskingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *maskingHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, MaskPII(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(maskAttr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h *maskingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	masked := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		masked[i] = maskAttr(a)
	}
	return &maskingHandler{next: h.next.WithAttrs(masked)}
}

func (h *maskingHandler) WithGroup(name string) slog.Handler {
	return &maskingHandler{next: h.next.WithGroup(name)}
}

func maskAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		s := v.String()
		if m := MaskPII(s); m != s {
			return slog.String(a.Key, m)
		}
		return slog.Attr{Key: a.Key, Value: v}
	case slog.KindGroup:
		group := v.Group()
		masked := make([]slog.Attr, len(group))
		for i, ga := range group {
			masked[i] = maskAttr(ga)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(masked...)}
	case slog.KindAny:
		if err, ok := v.Any().(error); ok && err != nil {
			text := err.Error()
			if m := MaskPII(text); m != text {
				return slog.String(a.Key, m)
			}
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}

// MaskPII hides e-mail addresses and phone numbers in s. An address keeps
// its first character and its domain (j***@example.com). A phone number
// keeps a leading + and its last two digits (+*********67). Recognised as a
// phone: a run of digits with single spaces, dashes or parentheses between
// groups, standing on its own (no letter, digit, '_', '-', '.' or '@'
// glued to either end), that has
//
//   - a leading + and 10 to 15 digits, or
//   - 11 digits starting with 7 or 8, or 10 digits starting with 7 or 9
//     (Kazakh and Russian numbers written without the +).
//
// Groups after the first need at least two digits, so dates, times,
// versions, IP addresses, UUIDs and trace IDs stay as they are. Long
// numbers formatted like that with spaces (7 500 000 000) are masked too:
// masking a little too much is the safe side.
func MaskPII(s string) string {
	if !mightContainPII(s) {
		return s
	}
	var b strings.Builder
	last := 0 // s[last:] is not copied to b yet
	for i := 0; i < len(s); {
		c := s[i]
		if c == '@' {
			if start, end, ok := emailAround(s, i); ok && start >= last {
				b.WriteString(s[last:start])
				b.WriteByte(s[start])
				b.WriteString("***")
				b.WriteString(s[i:end])
				last, i = end, end
				continue
			}
			i++
			continue
		}
		if (c == '+' || c == '(' || isDigit(c)) && (i == 0 || phoneLeftBoundary(s[i-1])) {
			end, digits, plus, ok := phoneAt(s, i)
			if ok {
				b.WriteString(s[last:i])
				if plus {
					b.WriteByte('+')
				}
				b.WriteString(strings.Repeat("*", len(digits)-2))
				b.WriteString(digits[len(digits)-2:])
				last, i = end, end
				continue
			}
			if end > i {
				// Skip the whole run: retrying from a digit in its middle
				// would mask a piece of a longer number or an ID.
				i = end
				continue
			}
		}
		i++
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// mightContainPII is the cheap test that keeps MaskPII from scanning lines
// that cannot hold an address or a phone number.
func mightContainPII(s string) bool {
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '@' {
			return true
		}
		if isDigit(c) {
			digits++
			if digits >= 10 {
				return true
			}
		}
	}
	return false
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isWordByte(c byte) bool { return isLetter(c) || isDigit(c) || c == '_' }

func isEmailLocalByte(c byte) bool {
	return isLetter(c) || isDigit(c) || c == '.' || c == '_' || c == '%' || c == '+' || c == '-'
}

// emailAround checks for an address around the '@' at s[at]. start is the
// first byte of the local part, end is just past the domain.
func emailAround(s string, at int) (start, end int, ok bool) {
	start = at
	for start > 0 && isEmailLocalByte(s[start-1]) {
		start--
	}
	if start == at {
		return 0, 0, false
	}
	end = at + 1
	for end < len(s) && (isLetter(s[end]) || isDigit(s[end]) || s[end] == '.' || s[end] == '-') {
		end++
	}
	for end > at+1 && (s[end-1] == '.' || s[end-1] == '-') {
		end--
	}
	domain := s[at+1 : end]
	dot := strings.LastIndexByte(domain, '.')
	if dot <= 0 || len(domain)-dot-1 < 2 {
		return 0, 0, false
	}
	for i := dot + 1; i < len(domain); i++ {
		if !isLetter(domain[i]) {
			return 0, 0, false
		}
	}
	return start, end, true
}

// phoneLeftBoundary reports whether a phone number may start right after b.
func phoneLeftBoundary(b byte) bool {
	return !isWordByte(b) && b != '-' && b != '.' && b != '@' && b != '+'
}

func isPhoneSeparator(c byte) bool { return c == ' ' || c == '-' || c == '(' || c == ')' }

// phoneAt checks for a phone number starting at s[i] (a '+', '(' or digit).
// end is where the scanned run stops, also when it is not a phone number,
// so the caller can skip it as a whole.
func phoneAt(s string, i int) (end int, digits string, plus bool, ok bool) {
	j := i
	if s[j] == '+' {
		plus = true
		j++
	}
	// The run: digits and separators, at most three separators in a row.
	runEnd, sepRun := j, 0
	for runEnd < len(s) {
		c := s[runEnd]
		if isDigit(c) {
			sepRun = 0
		} else if isPhoneSeparator(c) {
			sepRun++
			if sepRun > 3 {
				break
			}
		} else {
			break
		}
		runEnd++
	}
	// Trailing separators are not part of the number.
	end = runEnd
	for end > j && !isDigit(s[end-1]) {
		end--
	}
	if end == j {
		return i + 1, "", false, false
	}
	// The number has to stand on its own: nothing glued to its end that
	// makes it part of a word, an address, a decimal or an ID.
	if end < len(s) {
		next := s[end]
		var after byte
		if end+1 < len(s) {
			after = s[end+1]
		}
		switch {
		case isWordByte(next), next == '@', next == '+':
			return runEnd, "", false, false
		case (next == '.' || next == '-') && isWordByte(after):
			return runEnd, "", false, false
		}
	}
	var d []byte
	groupLen, groups := 0, 0
	for k := j; k < end; k++ {
		c := s[k]
		if isDigit(c) {
			d = append(d, c)
			groupLen++
			continue
		}
		if groupLen > 0 {
			if groups > 0 && groupLen < 2 {
				return runEnd, "", false, false
			}
			groups++
			groupLen = 0
		}
	}
	if groups > 0 && groupLen < 2 {
		return runEnd, "", false, false
	}
	n := len(d)
	switch {
	case plus:
		ok = n >= 10 && n <= 15
	case n == 11:
		ok = d[0] == '7' || d[0] == '8'
	case n == 10:
		ok = d[0] == '7' || d[0] == '9'
	}
	if !ok {
		return runEnd, "", false, false
	}
	return end, string(d), plus, true
}
