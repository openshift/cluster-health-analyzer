package framework

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManifestForApply(t *testing.T) {
	saved := []byte(`{
		"apiVersion":"v1", "kind":"ConfigMap",
		"metadata":{
			"name":"custom-rules", "namespace":"cha-test",
			"resourceVersion":"100", "uid":"old-uid",
			"creationTimestamp":"2024-07-01T00:00:00Z", "generation":2,
			"deletionTimestamp":null, "deletionGracePeriodSeconds":0,
			"managedFields":[{"manager":"oc"}],
			"labels":{"keep":"label"},
			"annotations":{"keep":"annotation", "kubectl.kubernetes.io/last-applied-configuration":"stale"},
			"ownerReferences":[{"apiVersion":"v1", "kind":"Example", "name":"owner", "uid":"owner-uid"}]
		},
		"data":{"rules.yaml":"original rules", "extra":"preserve"},
		"binaryData":{"extra.bin":"AAE="}, "immutable":false, "status":{}
	}`)
	manifest, err := manifestForApply(saved)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"apiVersion":"v1", "kind":"ConfigMap",
		"metadata":{
			"name":"custom-rules", "namespace":"cha-test",
			"labels":{"keep":"label"}, "annotations":{"keep":"annotation"},
			"ownerReferences":[{"apiVersion":"v1", "kind":"Example", "name":"owner", "uid":"owner-uid"}]
		},
		"data":{"rules.yaml":"original rules", "extra":"preserve"},
		"binaryData":{"extra.bin":"AAE="}, "immutable":false
	}`, manifest)
	// Sanitizing twice must not change the restore payload.
	again, err := manifestForApply([]byte(manifest))
	require.NoError(t, err)
	require.JSONEq(t, manifest, again)
	var original map[string]interface{}
	require.NoError(t, json.Unmarshal(saved, &original))
	require.Equal(t, "100", original["metadata"].(map[string]interface{})["resourceVersion"])
}

func TestManifestForApplyRejectsInvalidResource(t *testing.T) {
	for _, input := range []string{"invalid", "null", "{}", `{"metadata":null}`, `{"metadata":"not an object"}`} {
		_, err := manifestForApply([]byte(input))
		require.Error(t, err, "input: %s", input)
	}
}
