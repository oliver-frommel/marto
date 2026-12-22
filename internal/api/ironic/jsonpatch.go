package ironic

import (
	"encoding/json"
	"strings"

	"github.com/oliver-frommel/marto/internal/domain"
)

// PatchOp represents a single RFC 6902 JSON Patch operation sent by BMO/Gophercloud.
type PatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// applyJSONPatch applies RFC 6902 add/replace/remove operations to a JSON-serializable struct.
// It unmarshals into a fresh zero value before replacing *target so that "remove" operations
// actually delete map keys and clear removed struct fields (Go's json.Unmarshal merges into
// existing non-nil maps and leaves omitted struct fields untouched).
func applyJSONPatch[T any](target *T, ops []PatchOp) error {
	raw, err := json.Marshal(target)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}

	for _, op := range ops {
		if !strings.HasPrefix(op.Path, "/") {
			return domain.BadRequest("json patch path %q must start with '/'", op.Path)
		}
		tokens := parseJSONPointer(op.Path)
		if len(tokens) == 0 {
			return domain.BadRequest("json patch path %q cannot be empty", op.Path)
		}
		switch op.Op {
		case "add", "replace":
			if err := setPath(doc, tokens, op.Value, op.Op == "replace"); err != nil {
				return err
			}
		case "remove":
			if err := deletePath(doc, tokens); err != nil {
				return err
			}
		default:
			return domain.BadRequest("unsupported json patch op %q", op.Op)
		}
	}

	patched, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	var next T
	if err := json.Unmarshal(patched, &next); err != nil {
		return err
	}
	*target = next
	return nil
}

func parseJSONPointer(path string) []string {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		p = strings.ReplaceAll(p, "~1", "/")
		p = strings.ReplaceAll(p, "~0", "~")
		out = append(out, p)
	}
	return out
}

func setPath(doc map[string]any, tokens []string, value any, mustExist bool) error {
	cur := doc
	for i := 0; i < len(tokens)-1; i++ {
		key := tokens[i]
		next, ok := cur[key]
		if !ok || next == nil {
			if mustExist && i > 0 {
				return domain.BadRequest("json patch path segment %q does not exist", key)
			}
			child := make(map[string]any)
			cur[key] = child
			cur = child
			continue
		}
		child, ok := next.(map[string]any)
		if !ok {
			return domain.BadRequest("json patch path segment %q is not an object", key)
		}
		cur = child
	}
	last := tokens[len(tokens)-1]
	// Note: Ironic allows "replace" on top-level/nested map keys even when previously omitted.
	cur[last] = value
	return nil
}

func deletePath(doc map[string]any, tokens []string) error {
	cur := doc
	for i := 0; i < len(tokens)-1; i++ {
		key := tokens[i]
		next, ok := cur[key]
		if !ok || next == nil {
			return domain.BadRequest("json patch path segment %q does not exist", key)
		}
		child, ok := next.(map[string]any)
		if !ok {
			return domain.BadRequest("json patch path segment %q is not an object", key)
		}
		cur = child
	}
	last := tokens[len(tokens)-1]
	if _, ok := cur[last]; !ok {
		return domain.BadRequest("json patch path %q does not exist", "/"+strings.Join(tokens, "/"))
	}
	delete(cur, last)
	return nil
}
