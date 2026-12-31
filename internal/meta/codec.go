package meta

import (
	"encoding/binary"
	"errors"
	"maps"
	"reflect"
	"slices"

	"github.com/shamaton/msgpack/v3"
)

// All that is kept and sent is msgpack, and the same value has the same bytes on
// every master.

func marshal(v any) ([]byte, error) { return msgpack.Marshal(v) }

// unmarshal reads what marshal wrote. Fields it doesn't know are passed over. The
// library's bytes are part of what it reads, which its owner may use again: it gets
// a copy.
func unmarshal(b []byte, v any) error {
	if len(b) == 1 && b[0] == 0xc0 { // which it takes for a pointer only
		reflect.ValueOf(v).Elem().SetZero()
		return nil
	}
	return msgpack.Unmarshal(slices.Clone(b), v)
}

// Texts and Lists are written in the order of their keys. A plain map isn't.
type (
	Texts map[string]string
	Lists map[string][]string
)

func init() {
	write(func(b []byte, m Texts) []byte { return sorted(b, m, appendText) })
	write(func(b []byte, m Lists) []byte {
		return sorted(b, m, func(b []byte, l []string) []byte {
			if l == nil {
				return append(b, 0xc0)
			}
			b = appendLength(b, len(l), 0x90, 16, 0xdc)
			for _, s := range l {
				b = appendText(b, s)
			}
			return b
		})
	})
}

// write has fn write all of a type. How it is read stays as it is.
func write[T any](fn func([]byte, T) []byte) {
	if err := msgpack.AddExtCoder(writer[T](fn), nothing{}); err != nil {
		panic(err)
	}
}

type writer[T any] func([]byte, T) []byte

func (w writer[T]) Code() int8         { return nothing{}.Code() }
func (w writer[T]) Type() reflect.Type { return reflect.TypeFor[T]() }
func (w writer[T]) CalcByteSize(v reflect.Value) (int, error) {
	return len(w(nil, v.Interface().(T))), nil
}
func (w writer[T]) WriteToBytes(v reflect.Value, at int, b *[]byte) int {
	return at + len(w((*b)[at:at], v.Interface().(T)))
}

// nothing reads nothing. Its code is that of time.Time, for which the library has
// its own and passes over others. With any other it would be asked for each value.
type nothing struct{}

func (nothing) Code() int8               { return -1 }
func (nothing) IsType(int, *[]byte) bool { return false }
func (nothing) AsValue(int, reflect.Kind, *[]byte) (any, int, error) {
	return nil, 0, errors.ErrUnsupported
}

func sorted[V any](b []byte, m map[string]V, value func([]byte, V) []byte) []byte {
	if m == nil {
		return append(b, 0xc0)
	}
	b = appendLength(b, len(m), 0x80, 16, 0xde)
	for _, k := range slices.Sorted(maps.Keys(m)) {
		b = value(appendText(b, k), m[k])
	}
	return b
}

func appendText(b []byte, s string) []byte {
	if n := len(s); n >= 32 && n < 256 {
		b = append(b, 0xd9, byte(n))
	} else {
		b = appendLength(b, n, 0xa0, 32, 0xda)
	}
	return append(b, s...)
}

// appendLength is for up to few in one byte with short, else in two or four bytes
// after long or the one that follows it.
func appendLength(b []byte, n int, short byte, few int, long byte) []byte {
	switch {
	case n < few:
		return append(b, short|byte(n))
	case n < 1<<16:
		return binary.BigEndian.AppendUint16(append(b, long), uint16(n))
	}
	return binary.BigEndian.AppendUint32(append(b, long+1), uint32(n))
}
