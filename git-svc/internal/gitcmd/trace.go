package gitcmd

import (
	"context"
	"errors"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/git2-project/git2-codeplane/git-svc/internal/telemetry"
)

// startSpan starts a span for one git process, named after the subcommand,
// such as "git upload-pack". It does so only inside a traced request: a git
// call without a parent span (the maintenance job, startup checks) gets no
// trace of its own. The returned function ends the span with the call's
// error. Arguments are not recorded, as they hold paths and object IDs.
func startSpan(ctx context.Context, args []string) (context.Context, func(error)) {
	if !trace.SpanFromContext(ctx).SpanContext().IsValid() {
		return ctx, func(error) {}
	}
	sub := subcommand(args)
	ctx, span := telemetry.Tracer().Start(ctx, "git "+sub, trace.WithAttributes(attribute.String("git.subcommand", sub)))
	return ctx, func(err error) {
		if err != nil {
			var gitErr *Error
			if errors.As(err, &gitErr) {
				span.SetAttributes(attribute.Int("process.exit.code", gitErr.ExitCode))
			}
			span.SetStatus(codes.Error, "git failed")
		}
		span.End()
	}
}

// subcommand returns git's subcommand in args: the first argument that is
// not a global option. "-c" takes the next argument as its value.
func subcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-c" || a == "-C":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return "unknown"
}
