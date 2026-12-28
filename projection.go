package replikator

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/robertkrimen/otto"
	"github.com/robertkrimen/otto/parser"
	_ "github.com/robertkrimen/otto/underscore"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ErrScriptTimeout is returned when a JavaScript modification exceeds its deadline.
var ErrScriptTimeout = errors.New("script timeout")

// ReplicaProjectionSpec configures how a source object is projected into a managed replica.
type ReplicaProjectionSpec struct {
	SourceCluster   string
	SourceNamespace string
	SourceName      string
	TargetCluster   string
	TargetName      string
	JSONPatch       []any
	JavaScript      string
	ScriptTimeout   time.Duration
}

// ReplicaProjection owns the pure transformation, sanitization, fingerprinting, and ownership
// invariants for a replication rule.
type ReplicaProjection struct {
	sourceCluster   string
	sourceNamespace string
	sourceName      string
	targetCluster   string
	targetName      string
	jsonpatch       jsonpatch.Patch
	javascript      string
	scriptTimeout   time.Duration
}

// PreparedReplica is a transformed, sanitized, and annotated replica ready to be stamped
// with a destination namespace.
type PreparedReplica struct {
	base *unstructured.Unstructured
}

// ForNamespace returns an independent copy of the replica targeting namespace.
func (r *PreparedReplica) ForNamespace(namespace string) *unstructured.Unstructured {
	obj := r.base.DeepCopy()
	obj.SetNamespace(namespace)
	return obj
}

// NewReplicaProjection compiles and validates a ReplicaProjectionSpec.
func NewReplicaProjection(spec ReplicaProjectionSpec) (*ReplicaProjection, error) {
	srcCluster := strings.TrimSpace(spec.SourceCluster)
	if srcCluster == "" {
		srcCluster = DefaultClusterName
	}
	dstCluster := strings.TrimSpace(spec.TargetCluster)
	if dstCluster == "" {
		dstCluster = DefaultClusterName
	}
	targetName := strings.TrimSpace(spec.TargetName)
	if targetName == "" {
		targetName = strings.TrimSpace(spec.SourceName)
	}

	var patch jsonpatch.Patch
	if len(spec.JSONPatch) > 0 {
		buf, err := json.Marshal(spec.JSONPatch)
		if err != nil {
			return nil, fmt.Errorf("modification.jsonpatch: %w", err)
		}
		patch, err = jsonpatch.DecodePatch(buf)
		if err != nil {
			return nil, fmt.Errorf("modification.jsonpatch: %w", err)
		}
	}

	js := strings.TrimSpace(spec.JavaScript)
	if js != "" {
		if _, err := parser.ParseFile(nil, "", js, 0); err != nil {
			return nil, fmt.Errorf("modification.javascript: %w", err)
		}
	}

	timeout := spec.ScriptTimeout
	if timeout <= 0 {
		timeout = javascriptTimeout
	}

	return &ReplicaProjection{
		sourceCluster:   srcCluster,
		sourceNamespace: strings.TrimSpace(spec.SourceNamespace),
		sourceName:      strings.TrimSpace(spec.SourceName),
		targetCluster:   dstCluster,
		targetName:      targetName,
		jsonpatch:       patch,
		javascript:      js,
		scriptTimeout:   timeout,
	}, nil
}

// Fingerprint computes a stable digest of src after stripping status and volatile identity metadata.
func (p *ReplicaProjection) Fingerprint(src *unstructured.Unstructured) (string, error) {
	obj := src.DeepCopy()
	sanitizeForApply(obj, p.sourceNamespace, p.sourceName)
	buf, err := obj.MarshalJSON()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]), nil
}

// Prepare applies JSONPatch and JavaScript modifications before stripping volatile fields,
// then stamps the replica name and ownership annotations.
func (p *ReplicaProjection) Prepare(src *unstructured.Unstructured) (*PreparedReplica, error) {
	var obj *unstructured.Unstructured
	if len(p.jsonpatch) == 0 && p.javascript == "" {
		obj = src.DeepCopy()
	} else {
		buf, err := src.MarshalJSON()
		if err != nil {
			return nil, err
		}
		if len(p.jsonpatch) > 0 {
			buf, err = p.jsonpatch.Apply(buf)
			if err != nil {
				return nil, fmt.Errorf("jsonpatch: %w", err)
			}
		}
		if p.javascript != "" {
			buf, err = evaluateJavaScript(buf, p.javascript, p.scriptTimeout)
			if err != nil {
				return nil, fmt.Errorf("javascript: %w", err)
			}
		}
		obj = &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON(buf); err != nil {
			return nil, err
		}
		if obj.Object == nil {
			return nil, errors.New("modification produced null object")
		}
	}

	sanitizeForApply(obj, "", p.targetName)
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[AnnotationManaged] = "true"
	annotations[AnnotationSourceCluster] = p.sourceCluster
	annotations[AnnotationSourceNamespace] = p.sourceNamespace
	annotations[AnnotationSourceName] = p.sourceName
	obj.SetAnnotations(annotations)
	return &PreparedReplica{base: obj}, nil
}

// Owns reports whether obj carries ownership annotations matching this projection.
// Legacy replicas without AnnotationSourceCluster match only default-to-default tasks.
func (p *ReplicaProjection) Owns(obj *unstructured.Unstructured) bool {
	if obj == nil {
		return false
	}
	annotations := obj.GetAnnotations()
	if annotations[AnnotationManaged] != "true" ||
		annotations[AnnotationSourceNamespace] != p.sourceNamespace ||
		annotations[AnnotationSourceName] != p.sourceName {
		return false
	}
	srcCluster := annotations[AnnotationSourceCluster]
	if srcCluster == "" {
		return p.sourceCluster == p.targetCluster && p.sourceCluster == DefaultClusterName
	}
	return srcCluster == p.sourceCluster
}

func evaluateJavaScript(src []byte, script string, timeout time.Duration) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			if r == ErrScriptTimeout {
				err = ErrScriptTimeout
				return
			}
			if e, ok := r.(error); ok {
				err = e
				return
			}
			err = fmt.Errorf("javascript panic: %v", r)
		}
	}()

	vm := otto.New()
	// Buffered so a timeout firing as Run returns cannot block the timer goroutine.
	// The channel is left open: closing it makes otto call a nil interrupt function.
	vm.Interrupt = make(chan func(), 1)

	timer := time.AfterFunc(timeout, func() {
		vm.Interrupt <- func() {
			panic(ErrScriptTimeout)
		}
	})
	defer timer.Stop()

	if err = vm.Set("raw_resource", string(src)); err != nil {
		return nil, err
	}
	if _, err = vm.Run("var resource = JSON.parse(raw_resource);"); err != nil {
		return nil, err
	}
	if _, err = vm.Run(script); err != nil {
		return nil, err
	}
	val, err := vm.Run("JSON.stringify(resource)")
	if err != nil {
		return nil, err
	}
	raw, err := val.ToString()
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace([]byte(raw))
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, errors.New("javascript must produce a JSON object")
	}
	return trimmed, nil
}

// sanitizeForApply drops status and identity metadata that must not be copied,
// then pins the replica name and optional namespace.
func sanitizeForApply(obj *unstructured.Unstructured, namespace, name string) {
	if obj.Object == nil {
		obj.Object = map[string]any{}
	}
	unstructured.RemoveNestedField(obj.Object, "status")
	labels := obj.GetLabels()
	annotations := obj.GetAnnotations()
	obj.Object["metadata"] = map[string]any{}
	obj.SetName(name)
	if namespace != "" {
		obj.SetNamespace(namespace)
	}
	if len(labels) > 0 {
		obj.SetLabels(labels)
	}
	if len(annotations) > 0 {
		obj.SetAnnotations(annotations)
	}
}
