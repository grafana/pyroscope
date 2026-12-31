package convert

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
)

func TestParseGroups(t *testing.T) {
	t.Run("parses data correctly", func(t *testing.T) {
		r := bytes.NewReader([]byte("foo;bar 10\nfoo;baz 20\n"))
		result := []string{}
		ParseGroups(r, func(name []byte, val int) {
			result = append(result, fmt.Sprintf("%s %d", name, val))
		})
		assert.ElementsMatch(t, []string{"foo;bar 10", "foo;baz 20"}, result)
	})

	t.Run("returns an error when a line is too long", func(t *testing.T) {
		longLine := strings.Repeat("a;", bufio.MaxScanTokenSize) + "b 30\n"
		r := strings.NewReader("foo;bar 10\n" + longLine + "foo;baz 20\n")
		err := ParseGroups(r, func([]byte, int) {})
		assert.ErrorIs(t, err, bufio.ErrTooLong)
	})

	t.Run("returns the reader error", func(t *testing.T) {
		readErr := errors.New("read failed")
		r := io.MultiReader(strings.NewReader("foo;bar 10\n"), iotest.ErrReader(readErr))
		err := ParseGroups(r, func([]byte, int) {})
		assert.ErrorIs(t, err, readErr)
	})
}

func TestParseIndividualLines(t *testing.T) {
	t.Run("parses data correctly", func(t *testing.T) {
		r := bytes.NewReader([]byte("foo;bar\nfoo;baz\n"))
		result := []string{}
		ParseIndividualLines(r, func(name []byte, val int) {
			result = append(result, fmt.Sprintf("%s %d", name, val))
		})
		assert.ElementsMatch(t, []string{"foo;bar 1", "foo;baz 1"}, result)
	})
}
