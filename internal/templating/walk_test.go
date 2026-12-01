package templating

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

type namedMap map[string]any

// DUP-06: one walker answers both "does it exist" and "can the path be
// resolved", through named map types and slices.
func TestWalk(t *testing.T) {
	data := map[string]any{
		"contact": map[string]any{
			"name":     "Ada",
			"metadata": namedMap{"plan": "gold"},
			"tags":     []any{"vip", "new"},
		},
	}

	v, exists, resolvable := Walk(data, "contact.name")
	assert.Equal(t, "Ada", v)
	assert.True(t, exists)
	assert.True(t, resolvable)

	v, _, _ = Walk(data, "contact.metadata.plan")
	assert.Equal(t, "gold", v, "named map types are walked like plain maps")

	v, _, _ = Walk(data, "contact.tags[1]")
	assert.Equal(t, "new", v)

	_, exists, resolvable = Walk(data, "contact.missing")
	assert.False(t, exists)
	assert.True(t, resolvable, "the parent exists, so the path names a place")

	_, exists, resolvable = Walk(data, "nope.missing")
	assert.False(t, exists)
	assert.False(t, resolvable)
}

// The missing-variable policy is explicit per call site.
func TestRender_MissingPolicyAndEscaping(t *testing.T) {
	data := map[string]any{"name": `a"b`, "items": []any{`x"y`}}
	assert.Equal(t, "Hi , ", Render("Hi {{nope.x}}, {{missing}}", data, Options{}))
	assert.Equal(t, "Hi {{nope.x}}, ", Render("Hi {{nope.x}}, {{missing}}", data, Options{Missing: MissingKeep}))
	assert.Equal(t, `a\"b`, Render("{{name}}", data, Options{Escape: EscapeJSON}))
	assert.Equal(t, `x\"y;`, Render("{{for i in items}}{{i}};{{endfor}}", data, Options{Escape: EscapeJSON}),
		"values inside loops are escaped too")
}
