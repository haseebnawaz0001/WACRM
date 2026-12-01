package handlers

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/expr-lang/expr"
	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/crmcontext"
)

// The chatbot flow's expression environment.
//
// The runtime (runChatGraph) and the flow builder's preview
// (PreviewFlowEvaluate) both evaluate conditions and render messages through
// the functions in this file, so the preview cannot drift from what the real
// bot does (review SEC-21 / DUP-15). The preview used to rewrite expressions
// into JavaScript and run them in the browser, which disagreed with expr-lang
// on `contains`, `in`, `matches`, `??` and unknown identifiers, and ran the
// author's text as code.

const (
	// maxConditionExpressionLen caps the source of one condition. Real
	// conditions are a line or two; the cap bounds compile cost on text an
	// author controls.
	maxConditionExpressionLen = 2000

	// maxConditionExpressionNodes caps the compiled AST. expr-lang has no
	// wall-clock timeout; together with the length cap and the VM's default
	// memory budget, this bounds the work one expression can ask for.
	maxConditionExpressionNodes = 500
)

// flowVars is what a flow's templates and conditions are evaluated against.
//
// The CRM namespace is authoritative and session data is layered on top,
// except under the reserved roots: a flow that stored a variable called
// "contact" must not be able to rewrite who the conversation is with.
func flowVars(crm map[string]any, session map[string]any) map[string]any {
	out := make(map[string]any, len(crm)+len(session))
	maps.Copy(out, crm)
	for key, value := range session {
		if crmcontext.IsReserved(key) {
			continue
		}
		out[key] = value
	}
	return out
}

// flowCRMNamespace builds the contact.*, conversation.*, org.* namespace a
// flow sees, with the legacy aliases older flows still use.
func (a *App) flowCRMNamespace(orgID uuid.UUID, opts crmcontext.Opts) (map[string]any, error) {
	return a.flowCRMNamespaceCtx(context.Background(), orgID, opts)
}

// flowCRMNamespaceCtx is flowCRMNamespace with the caller's context.
func (a *App) flowCRMNamespaceCtx(ctx context.Context, orgID uuid.UUID, opts crmcontext.Opts) (map[string]any, error) {
	crm, err := a.CRMContext().Build(ctx, orgID, opts)
	if err != nil {
		return nil, err
	}
	return crmcontext.WithLegacyAliases(crm), nil
}

// evaluateConditionExpression compiles + runs a boolean expression via
// expr-lang/expr against the flow's variables. The result is coerced to bool —
// non-bool truthy values count as true (matches expr's natural casting).
//
// The environment is the merged CRM namespace plus session data (plan 10, S6),
// not session data alone. Unknown identifiers resolve to nil, so
// `status != "active"` is true when status isn't set rather than an error.
func evaluateConditionExpression(expression string, data map[string]any) (bool, error) {
	if len(expression) > maxConditionExpressionLen {
		return false, fmt.Errorf("compile: expression is longer than %d characters", maxConditionExpressionLen)
	}

	env := make(map[string]any, len(data))
	maps.Copy(env, data)

	program, err := expr.Compile(expression,
		expr.Env(env),
		expr.AllowUndefinedVariables(),
		expr.MaxNodes(maxConditionExpressionNodes),
	)
	if err != nil {
		return false, fmt.Errorf("compile: %w", err)
	}
	out, err := expr.Run(program, env)
	if err != nil {
		return false, fmt.Errorf("run: %w", err)
	}
	switch v := out.(type) {
	case bool:
		return v, nil
	case nil:
		return false, nil
	case string:
		return v != "" && strings.ToLower(v) != "false", nil
	case float64:
		return v != 0, nil
	case int:
		return v != 0, nil
	}
	// Anything else (slices, maps) counts as truthy if non-nil.
	return out != nil, nil
}
