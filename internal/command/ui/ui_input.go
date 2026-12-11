// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package ui

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode"

	"github.com/bgentry/speakeasy"
	"github.com/hashicorp/terraform/internal/terraform"
	"github.com/mattn/go-isatty"
	"github.com/mitchellh/colorstring"
)

// uIInput is an implementation of terraform.UIInput that asks the CLI
// for input stdin.
type uIInput struct {
	// Colorize will color the output.
	Colorize *colorstring.Colorize

	// Reader and Writer for IO. If these aren't set, they will default to
	// Stdin and Stdout respectively.
	Reader io.Reader
	Writer io.Writer

	// Test input responses for automated testing.
	testInputResponseMap map[string]string

	listening int32
	result    chan string
	err       chan string
	bufReader *bufio.Reader

	interrupted bool
	l           sync.Mutex
	once        sync.Once
}

var stdinReader = sync.OnceValue(func() *bufio.Reader {
	return bufio.NewReader(os.Stdin)
})

func (i *uIInput) reader() *bufio.Reader {
	if i.Reader == os.Stdin {
		return stdinReader()
	}
	if i.bufReader == nil {
		i.bufReader = bufio.NewReader(i.Reader)
	}
	return i.bufReader
}

// The InputRequester interface is used by calling code to interact with the UI input system.
//
// To force use of constructors and enable uiInput not being exported,
// we make calling code use interfaces.
type InputRequester interface {
	terraform.UIInput
}

type InputRequesterForTest interface {
	terraform.UIInput
	InputRequester

	// Used for integration testing external to the ui package.
	RemainingTestInputResponses() map[string]string
}

type UIInputOptions struct {
	Colorize *colorstring.Colorize
}

func NewUIInput(opts UIInputOptions) InputRequester {
	i := &uIInput{
		Colorize: opts.Colorize,
	}

	i.once.Do(i.init)

	// Always use stdin/stdout for input and output when
	// the CLI is used in non-test scenarios.
	i.Reader = os.Stdin
	i.Writer = os.Stdout

	return i
}

// NewUIInputForTests creates a new UI input instance for testing purposes, using the provided test input responses.
func NewUIInputForTests(t *testing.T, opts UIInputOptions, testInputResponseMap map[string]string) InputRequesterForTest {
	i := NewUIInput(opts).(*uIInput)

	// Leave i.Reader set as stdin; tests will fail due to receiving only EOF input.

	i.Writer = io.Discard // Use NewUIInputForTestsWithWriter if output shouldn't be discarded

	// Input will be read from this map, instead of from stdin
	i.testInputResponseMap = testInputResponseMap

	return i
}

// NewUIInputForTests creates a new UI input instance for testing purposes, using the provided test input responses.
// Also, prompts shown to the user will be printed to the provided writer.
func NewUIInputForTestsWithWriter(t *testing.T, opts UIInputOptions, testInputResponseMap map[string]string, w io.Writer) InputRequesterForTest {
	i := NewUIInputForTests(t, opts, testInputResponseMap).(*uIInput)

	// Output usually written to stdout will go to this test-provided writer.
	i.Writer = w

	return i
}

// Implements InputRequesterForTest.
func (i *uIInput) RemainingTestInputResponses() map[string]string {
	// Entries are deleted as they are consumed.
	return i.testInputResponseMap
}

// Implements terraform.UIInput.
func (i *uIInput) Input(ctx context.Context, opts *terraform.InputOpts) (string, error) {
	// Make sure we only ask for input once at a time. Terraform
	// should enforce this, but it doesn't hurt to verify.
	i.l.Lock()
	defer i.l.Unlock()

	// If we're interrupted, then don't ask for input
	if i.interrupted {
		return "", errors.New("interrupted")
	}

	log.Printf("[DEBUG] command: asking for input: %q", opts.Query)

	// Listen for interrupts so we can cancel the input ask
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	// Build the output format for asking
	var buf bytes.Buffer
	buf.WriteString("[reset]")
	buf.WriteString(fmt.Sprintf("[bold]%s[reset]\n", opts.Query))
	if opts.Description != "" {
		s := bufio.NewScanner(strings.NewReader(opts.Description))
		for s.Scan() {
			buf.WriteString(fmt.Sprintf("  %s\n", s.Text()))
		}
		buf.WriteString("\n")
	}
	if opts.Default != "" {
		buf.WriteString("  [bold]Default:[reset] ")
		buf.WriteString(opts.Default)
		buf.WriteString("\n")
	}
	buf.WriteString("  [bold]Enter a value:[reset] ")

	// Ask the user for their input
	if _, err := fmt.Fprint(i.Writer, i.Colorize.Color(buf.String())); err != nil {
		return "", err
	}

	// testInputResponseMap is used for tests' mocked responses to prompts.
	// These are based on the query ID.
	if len(i.testInputResponseMap) != 0 {
		v, ok := i.testInputResponseMap[opts.Id]
		if !ok {
			return "", fmt.Errorf("unexpected input request in test: %s", opts.Id)
		}

		delete(i.testInputResponseMap, opts.Id)

		// Print a newline so that any further output starts properly
		// on a new line.
		fmt.Fprintln(i.Writer)

		return v, nil
	}

	// Listen for the input in a goroutine. This will allow us to
	// interrupt this if we are interrupted (SIGINT).
	go func() {
		if !atomic.CompareAndSwapInt32(&i.listening, 0, 1) {
			return // We are already listening for input.
		}
		defer atomic.CompareAndSwapInt32(&i.listening, 1, 0)

		var line string
		var err error
		if opts.Secret && isatty.IsTerminal(os.Stdin.Fd()) {
			line, err = speakeasy.Ask("")
		} else {
			line, err = i.reader().ReadString('\n')
		}
		if err != nil {
			log.Printf("[ERR] UIInput scan err: %s", err)
			i.err <- string(err.Error())
		} else {
			i.result <- strings.TrimRightFunc(line, unicode.IsSpace)
		}
	}()

	select {
	case err := <-i.err:
		return "", errors.New(err)

	case line := <-i.result:
		fmt.Fprint(i.Writer, "\n")

		if line == "" {
			line = opts.Default
		}

		return line, nil
	case <-ctx.Done():
		// Print a newline so that any further output starts properly
		// on a new line.
		fmt.Fprintln(i.Writer)

		return "", ctx.Err()
	case <-sigCh:
		// Print a newline so that any further output starts properly
		// on a new line.
		fmt.Fprintln(i.Writer)

		// Mark that we were interrupted so future Ask calls fail.
		i.interrupted = true

		return "", errors.New("interrupted")
	}
}

func (i *uIInput) init() {
	i.result = make(chan string)
	i.err = make(chan string)

	if i.Colorize == nil {
		i.Colorize = &colorstring.Colorize{
			Colors:  colorstring.DefaultColors,
			Disable: true,
		}
	}
}
