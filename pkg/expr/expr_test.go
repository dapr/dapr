package expr_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/expr"
)

func TestEval(t *testing.T) {
	var e expr.Expr
	code := `(has(input.test) && input.test == 1234) || (has(result.test) && result.test == 5678)`
	err := e.DecodeString(code)
	require.NoError(t, err)
	assert.Equal(t, code, e.String())
	result, err := e.Eval(map[string]any{
		"input": map[string]any{
			"test": 1234,
		},
		"result": map[string]any{
			"test": 5678,
		},
	})
	require.NoError(t, err)
	assert.True(t, result.(bool))
}

func TestJSONMarshal(t *testing.T) {
	var e expr.Expr
	exprBytes := []byte(`"(has(input.test) && input.test == 1234) || (has(result.test) && result.test == 5678)"`)
	err := e.UnmarshalJSON(exprBytes)
	require.NoError(t, err)
	assert.Equal(t, `(has(input.test) && input.test == 1234) || (has(result.test) && result.test == 5678)`, e.Expr())
	_, err = e.MarshalJSON()
	require.NoError(t, err)
}

func TestDecodeStringUndeclaredReference(t *testing.T) {
	tests := map[string]struct {
		code string
		name string
	}{
		"global function":        {code: `foo(input.test)`, name: "foo"},
		"receiver function":      {code: `input.test.startsWit("a")`, name: "startsWit"},
		"function and variables": {code: `has(input.test) && bar(result)`, name: "bar"},
		"leading dot":            {code: `.foo == 1`, name: ".foo"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var e expr.Expr
			err := e.DecodeString(tc.code)
			require.ErrorContains(t, err, "undeclared reference to '"+tc.name+"'")
		})
	}
}

func TestEmptyProgramNoPanic(t *testing.T) {
	var e expr.Expr
	r, err := e.Eval(map[string]any{})

	assert.Nil(t, r)
	require.Error(t, err)
}

var result any

func BenchmarkEval(b *testing.B) {
	var e expr.Expr
	err := e.DecodeString(`(has(input.test) && input.test == 1234) || (has(result.test) && result.test == 5678)`)
	require.NoError(b, err)
	data := map[string]any{
		"input": map[string]any{
			"test": 1234,
		},
		"result": map[string]any{
			"test": 5678,
		},
	}
	var r any
	for range b.N {
		r, _ = e.Eval(data)
	}
	result = r
}
