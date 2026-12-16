package main

import (
	"context"

	"github.com/colony-2/c2ops/codex/internal/extensioncmd"
	"github.com/colony-2/c2ops/codex/pkg/codex"
)

func main() { extensioncmd.ExecMainMetered("codex", run) }

func run(ctx context.Context, input codex.ExecOpInput) (extensioncmd.Result[codex.ExecOpOutput], error) {
	output, err := codex.Run(codex.RequireManagedRetryRoute(ctx), input)
	if err != nil {
		return extensioncmd.Result[codex.ExecOpOutput]{Output: output}, err
	}
	return extensioncmd.Result[codex.ExecOpOutput]{Output: output, Objects: output.Objects}, nil
}
