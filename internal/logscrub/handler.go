// Package logscrub withholds unreviewed dependency log messages and attributes.
package logscrub

import (
	"context"
	_ "embed"
	"log/slog"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/BSVanon/Anvil/internal/netguard"
)

//go:embed dependency_messages.txt
var dependencyMessages string

// A message's numeric fields are listed by the call site that supplies them.
type messageRule map[string]string

var messages = readMessages(dependencyMessages)

const withheld = "dependency log withheld"

// Entries bind a source site to a literal message. The optional last column
// names a numeric field reviewed at that specific call site.
func readMessages(table string) map[string]messageRule {
	rules := make(map[string]messageRule)
	for line := range strings.Lines(table) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 2 || len(fields) > 3 {
			panic("logscrub: invalid dependency message entry")
		}
		message, err := strconv.Unquote(fields[1])
		if err != nil {
			panic(err)
		}
		if _, ok := rules[message]; !ok {
			rules[message] = nil
		}
		if len(fields) == 3 {
			_, site, _ := strings.Cut(fields[0], " ")
			if rules[message] == nil {
				rules[message] = make(messageRule)
			}
			rules[message][site] = fields[2]
		}
	}
	return rules
}

type handler struct {
	next      slog.Handler
	own       func() slog.Handler
	inherited []slog.Attr
	rules     map[string]messageRule
}

// Wrap filters dependency records before they reach next.
func Wrap(next slog.Handler) slog.Handler {
	return &handler{next: next, own: func() slog.Handler { return next }, rules: messages}
}

func (h *handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func packagePath(frame runtime.Frame) string {
	source := frame.Function
	base := strings.LastIndexByte(source, '/') + 1
	if end := strings.IndexByte(source[base:], '.'); end >= 0 {
		source = source[:base+end]
	}
	return source
}

func ownPackage(source string) bool {
	// Functions in the daemon's executable package have the runtime prefix main.
	return source == "main" || source == "github.com/BSVanon/Anvil" || strings.HasPrefix(source, "github.com/BSVanon/Anvil/")
}

// RepeatTemplate returns a replacement for an unreviewed dependency message
// when repeat counts are reported through the admin API.
func RepeatTemplate(record slog.Record) string {
	if _, allowed := messages[record.Message]; !allowed {
		frame, _ := runtime.CallersFrames([]uintptr{record.PC}).Next()
		if !ownPackage(packagePath(frame)) {
			return withheld
		}
	}
	return ""
}

func (h *handler) Handle(ctx context.Context, record slog.Record) error {
	frame, _ := runtime.CallersFrames([]uintptr{record.PC}).Next()
	source := packagePath(frame)
	if ownPackage(source) {
		return h.own().Handle(ctx, record)
	}

	rule, allowed := h.rules[record.Message]
	if !allowed {
		if source == "" {
			source = "unknown"
		}
		clean := slog.NewRecord(record.Time, record.Level, withheld, record.PC)
		clean.AddAttrs(slog.String("source", source))
		return h.next.Handle(ctx, clean)
	}

	clean := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)
	var numericKey string
	if len(rule) != 0 {
		site := source + "/" + frame.File[strings.LastIndexByte(frame.File, '/')+1:] + ":" + strconv.Itoa(frame.Line)
		numericKey = rule[site]
	}
	for _, attr := range h.inherited {
		addSafeAttr(&clean, attr, "")
	}
	record.Attrs(func(attr slog.Attr) bool {
		addSafeAttr(&clean, attr, numericKey)
		return true
	})
	return h.next.Handle(ctx, clean)
}

func addSafeAttr(record *slog.Record, attr slog.Attr, numericKey string) {
	// Never resolve a dependency's LogValuer or serialize arbitrary Any values.
	// Group names and free-form topic/service/mode strings can be client input.
	switch attr.Value.Kind() {
	case slog.KindGroup:
		for _, child := range attr.Value.Group() {
			addSafeAttr(record, child, "")
		}
	case slog.KindAny:
		if attr.Key == "error" || attr.Key == "err" {
			if err, ok := attr.Value.Any().(error); ok {
				record.AddAttrs(slog.String("error_class", netguard.ErrorClass(err)))
			}
		}
	case slog.KindInt64, slog.KindUint64:
		if numericKey != "" && attr.Key == numericKey {
			record.AddAttrs(attr)
		}
	}
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	attrs = slices.Clone(attrs)
	child := *h
	child.inherited = slices.Concat(h.inherited, attrs)
	// Let the text handler format an Anvil binding once, when an Anvil
	// record first uses it. A dependency binding can have a LogValuer.
	child.own = sync.OnceValue(func() slog.Handler { return h.own().WithAttrs(attrs) })
	return &child
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	child := *h
	child.own = sync.OnceValue(func() slog.Handler { return h.own().WithGroup(name) })
	return &child
}
