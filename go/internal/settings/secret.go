package settings

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"reflect"
)

// Redacted is what every formatter prints instead of a set secret. It is the
// control plane's placeholder (internal/ctl/settings.Redacted).
const Redacted = "<REDACTED>"

// Hidden holds the value of a Secret-class setting. Every way of printing it
// — fmt verbs including %#v, encoding/json, log/slog — yields Redacted (or ""
// when the value is empty, so "unset" stays observable, as in the ctl). The
// value is held by a closure, so even fmt's raw printing of a struct reached
// through an unexported field (which bypasses every method) shows a function
// address, not the value — a pointer would not do: fmt dereferences a
// pointer to a slice or map. Reveal is the one way to read it.
type Hidden[T any] struct{ get func() T }

// NewHidden wraps v.
func NewHidden[T any](v T) Hidden[T] { return Hidden[T]{get: func() T { return v }} }

// Reveal returns the value (the zero value for a zero Hidden).
func (s Hidden[T]) Reveal() T {
	if s.get == nil {
		var zero T
		return zero
	}
	return s.get()
}

// IsEmpty reports whether the value is unset or empty ("" / no elements / 0).
func (s Hidden[T]) IsEmpty() bool {
	if s.get == nil {
		return true
	}
	v := reflect.ValueOf(s.get())
	if !v.IsValid() {
		return true
	}
	switch v.Kind() {
	case reflect.String, reflect.Slice, reflect.Map:
		return v.Len() == 0
	}
	return v.IsZero()
}

// String is Redacted, or "" when empty.
func (s Hidden[T]) String() string {
	if s.IsEmpty() {
		return ""
	}
	return Redacted
}

// GoString keeps %#v from printing the value.
func (s Hidden[T]) GoString() string { return fmt.Sprintf("settings.Hidden(%q)", s.String()) }

// Format handles every fmt verb.
func (s Hidden[T]) Format(f fmt.State, verb rune) {
	if verb == 'v' && f.Flag('#') {
		_, _ = io.WriteString(f, s.GoString())
		return
	}
	_, _ = io.WriteString(f, s.String())
}

// MarshalJSON writes the redacted string.
func (s Hidden[T]) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// LogValue makes slog print the redacted string.
func (s Hidden[T]) LogValue() slog.Value { return slog.StringValue(s.String()) }

// revealAny is Reveal as an interface value, for CredentialValues only.
func (s Hidden[T]) revealAny() any { return s.Reveal() }

// revealer is what CredentialValues reads a Hidden[T] through.
type revealer interface{ revealAny() any }

// secretValue lets Load fill a Hidden[T] through reflection.
type secretValue interface {
	setAny(v any) bool
}

func (s *Hidden[T]) setAny(v any) bool {
	t, ok := v.(T)
	if !ok {
		return false
	}
	*s = NewHidden(t)
	return true
}
