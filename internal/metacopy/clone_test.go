package metacopy

import (
	"encoding/json"
	"testing"
)

func TestCloneNestedContainers(t *testing.T) {
	bytes := json.RawMessage("null")
	tags := []string{"one", "two"}
	src := map[string]any{"object": []map[string]any{{"body": bytes, "optional": nil}}, "prefix": tags[:1], "tags": tags}
	src["self"] = src
	clone := Clone(src)
	clone["self"].(map[string]any)["new"] = 1
	clone["object"].([]map[string]any)[0]["body"].(json.RawMessage)[0] = 'x'
	clone["tags"].([]string)[1] = "updated"
	if clone["new"] != 1 || src["new"] != nil || string(bytes) != "null" || tags[1] != "two" || len(clone["prefix"].([]string)) != 1 {
		t.Fatal("copy lost a cycle, changed a type or shared mutable data")
	}
}
