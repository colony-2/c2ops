package extensioncmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"reflect"
	"syscall"

	"github.com/colony-2/c2ops/codex/pkg/checkpoint"
	"github.com/colony-2/c2ops/codex/pkg/codex"
)

type ExternalRef struct {
	URL    string `json:"url"`
	Expand bool   `json:"expand,omitempty"`
}

type ArtifactRef struct {
	Kind     string       `json:"kind"`
	Name     string       `json:"name,omitempty"`
	External *ExternalRef `json:"external,omitempty"`
}

type Result[O any] struct {
	Output       O
	ArtifactRefs map[string]ArtifactRef
	Objects      map[string]checkpoint.Draft
	Metrics      *codex.MetricReport
}

type envelope[O any] struct {
	Output       O                           `json:"output,omitempty"`
	ArtifactRefs map[string]ArtifactRef      `json:"artifact_refs,omitempty"`
	Objects      map[string]checkpoint.Draft `json:"objects,omitempty"`
	Metrics      *codex.MetricReport         `json:"metrics,omitempty"`
}

func NewExternalArtifactRef(name string, url string, expand bool) ArtifactRef {
	return ArtifactRef{
		Kind: "external",
		Name: name,
		External: &ExternalRef{
			URL:    url,
			Expand: expand,
		},
	}
}

func Main[I any, O any](run func(context.Context, I) (Result[O], error)) {
	os.Exit(Run(run))
}

func MainMetered[I any, O any](op string, run func(context.Context, I) (Result[O], error)) {
	Main(metered(op, run))
}

func metered[I any, O any](op string, run func(context.Context, I) (Result[O], error)) func(context.Context, I) (Result[O], error) {
	return func(ctx context.Context, input I) (Result[O], error) {
		ctx, report := codex.WithTaskMetrics(ctx, op)
		result, err := run(ctx, input)
		result.Metrics = report()
		return result, err
	}
}

func Run[I any, O any](run func(context.Context, I) (Result[O], error)) int {
	return runCommand(run, false)
}

func ExecMainMetered[I any, O any](op string, run func(context.Context, I) (Result[O], error)) {
	os.Exit(runCommand(metered(op, run), true))
}

func runCommand[I any, O any](run func(context.Context, I) (Result[O], error), execProtocol bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if !execProtocol {
		_, _ = fmt.Fprintln(os.Stderr, "codex-op: waiting for JSON input on stdin")
	}
	input, err := readInput[I](ctx, os.Stdin)
	if err != nil {
		if execProtocol {
			if ctx.Err() != nil {
				_, _ = fmt.Fprintln(os.Stderr, "[codex_canceled] Codex was canceled before receiving extension input.")
			} else {
				_, _ = fmt.Fprintln(os.Stderr, "[codex_input] Check the JSON extension input.")
			}
		} else {
			_, _ = fmt.Fprintf(os.Stderr, "decode input: %v\n", err)
		}
		return 1
	}

	if !execProtocol {
		_, _ = fmt.Fprintln(os.Stderr, "codex-op: input decoded; starting invocation")
	}
	result, err := run(ctx, input)
	if err != nil && execProtocol {
		var control *codex.RetryControl
		if errors.As(err, &control) {
			if ctx.Err() != nil {
				_, _ = fmt.Fprintln(os.Stderr, "[codex_canceled] Codex was canceled before parking the retry.")
				return 1
			}
			if encodeErr := json.NewEncoder(os.Stdout).Encode(struct {
				Eagain *codex.RetryControl `json:"eagain"`
			}{control}); encodeErr != nil {
				_, _ = fmt.Fprintln(os.Stderr, "[codex_artifacts] Could not write the Codex retry response.")
				return 1
			}
			return 77
		}
		if result.Metrics != nil {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"output": nil, "metrics": result.Metrics})
		}
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	env := envelope[O]{
		Output:       result.Output,
		ArtifactRefs: result.ArtifactRefs,
		Objects:      result.Objects,
		Metrics:      result.Metrics,
	}
	if err != nil {
		env.Objects = nil
		var diagnostic any
		if hasEnvelopeData(env) {
			diagnostic = env
		} else if env.Metrics != nil {
			diagnostic = map[string]any{"output": nil, "metrics": env.Metrics}
		}
		if diagnostic != nil {
			if encodeErr := json.NewEncoder(os.Stdout).Encode(diagnostic); encodeErr != nil {
				_, _ = fmt.Fprintf(os.Stderr, "encode output: %v\n", encodeErr)
				return 1
			}
		}
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}

	if err := json.NewEncoder(os.Stdout).Encode(env); err != nil {
		if execProtocol {
			_, _ = fmt.Fprintln(os.Stderr, "[codex_artifacts] Could not write the Codex success response.")
			return 1
		}
		_, _ = fmt.Fprintf(os.Stderr, "encode output: %v\n", err)
		return 1
	}

	return 0
}

func decodeInput[I any](r io.Reader) (I, error) {
	var input I
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return input, err
	}
	// The protocol is one JSON value. Waiting for a second Decode requires EOF,
	// which interactive/container stdin transports may never send.
	return input, nil
}

func readInput[I any](ctx context.Context, stdin io.ReadCloser) (I, error) {
	type decoded struct {
		input I
		err   error
	}
	done := make(chan decoded, 1)
	go func() { input, err := decodeInput[I](stdin); done <- decoded{input, err} }()
	select {
	case result := <-done:
		return result.input, result.err
	case <-ctx.Done():
		_ = stdin.Close()
		var zero I
		return zero, fmt.Errorf("waiting for extension JSON input: %w; check c2j stdin forwarding (especially sandbox.type=shai)", ctx.Err())
	}
}

func hasEnvelopeData[O any](env envelope[O]) bool {
	if len(env.ArtifactRefs) > 0 {
		return true
	}
	value := reflect.ValueOf(env.Output)
	if !value.IsValid() {
		return false
	}
	return !value.IsZero()
}
