package replikator

import (
	"encoding/json"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestEvaluateJavaScriptModification(t *testing.T) {
	obj, err := json.Marshal(map[string]any{
		"hello": "world",
	})
	require.NoError(t, err)

	out, err := EvaluateJavaScriptModification(string(obj), `
	resource.hello = resource.hello.toUpperCase();
	`)
	require.NoError(t, err)

	var res map[string]any
	err = json.Unmarshal([]byte(out), &res)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"hello": "WORLD",
	}, res)
}

func TestEvaluateJavaScriptModificationTimeout(t *testing.T) {
	obj, err := json.Marshal(map[string]any{
		"hello": "world",
	})
	require.NoError(t, err)

	_, err = EvaluateJavaScriptModification(string(obj), `
	resource.hello = resource.hello.toUpperCase();
	while(true){}
	`)
	require.Error(t, err)
	require.Equal(t, ErrScriptTimeout, err)
}

func TestEvaluateJavaScriptModificationRejectsInvalidScript(t *testing.T) {
	_, err := EvaluateJavaScriptModification(`{"hello":"world"}`, `function(`)
	require.Error(t, err)

	for _, script := range []string{
		`resource = undefined`,
		`resource = null`,
		`resource = "string"`,
		`resource = 123`,
		`resource = [1, 2, 3]`,
	} {
		_, err = EvaluateJavaScriptModification(`{"hello":"world"}`, script)
		require.Error(t, err, "script: %s", script)
	}
}

func TestApplyJSONPatchRejectsNullObject(t *testing.T) {
	patch, err := jsonpatch.DecodePatch([]byte(`[{"op":"replace","path":"","value":null}]`))
	require.NoError(t, err)

	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret"}}
	_, err = applyJSONPatch(obj, patch)
	require.Error(t, err)
}
