package main

import (
	"context"
	"fmt"

	"github.com/colony-2/c2ops/rule_gate/internal/extensioncmd"
	"github.com/colony-2/c2ops/rule_gate/pkg/rulegate"
)

func main() {
	extensioncmd.Main(func(ctx context.Context, input rulegate.Input) (extensioncmd.Result[rulegate.Output], error) {
		metrics := new(extensioncmd.MetricReport)
		output, err := rulegate.EvaluateObserved(ctx, input, func(kind rulegate.RuleType, result string) {
			metrics.ObserveRule(string(kind), result)
		})
		if metrics.Version == 0 {
			metrics = nil
		}
		if err != nil {
			return extensioncmd.Result[rulegate.Output]{Metrics: metrics}, fmt.Errorf("rule_gate: %w", err)
		}
		return extensioncmd.Result[rulegate.Output]{Output: output, Metrics: metrics}, nil
	})
}
