// Package configedit checks config set edits that could lose settings or change unrelated ones.
package configedit

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

const keepaliveKey = "prompt_cache_keepalive"

// keepaliveDepth returns the index of prompt_cache_keepalive in a global or
// provider key, or -1.
func keepaliveDepth(parts []string) int {
	switch {
	case strings.EqualFold(parts[0], keepaliveKey):
		return 0
	case len(parts) > 2 && strings.EqualFold(parts[0], "providers") && strings.EqualFold(parts[2], keepaliveKey):
		return 2
	}
	return -1
}

// Prepare makes it safe to set parts, and returns the path to set.
// It refuses edits that would replace settings shared through YAML aliases. For
// prompt_cache_keepalive, where a lost or changed setting can cost money, it
// also refuses to change what other settings share, and a boolean sets enabled
// without dropping interval and max_requests.
func Prepare(root *yaml.Node, parts []string, value string) ([]string, error) {
	depth := keepaliveDepth(parts)
	keepalive := depth >= 0
	if depth == len(parts)-1 && value != "true" && value != "false" {
		return nil, fmt.Errorf("%s must be true or false; set enabled, interval, or max_requests separately", keepaliveKey)
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return parts, nil
	}
	shared := func(i int) error {
		return fmt.Errorf("%s is shared through a YAML anchor, alias, or merge key; change it with 'term-llm config edit'", strings.Join(parts[:max(i, 1)], "."))
	}
	node := root.Content[0]
	for i := 0; i < len(parts); i++ {
		if node.Kind == yaml.AliasNode || (keepalive && node.Anchor != "") {
			return nil, shared(i)
		}
		key, next, merged, err := child(node, parts[i], keepalive)
		if err != nil {
			return nil, err
		}
		last := i == len(parts)-1
		if next == nil {
			if merged && (!last || keepalive) {
				// A new mapping would hide the merged one, and a new field could
				// coexist with a merged one in another case.
				return nil, shared(i + 1)
			}
			return parts, nil
		}
		parts[i] = key
		if i == depth {
			switch {
			case next.Kind == yaml.AliasNode || next.Anchor != "":
				return nil, shared(i + 1)
			case last && next.Kind == yaml.MappingNode:
				parts = append(parts, "enabled")
			case !last && next.Kind == yaml.ScalarNode && next.ShortTag() == "!!bool":
				enabled := *next
				*next = yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "enabled"}, &enabled}}
			case !last && next.Kind != yaml.MappingNode && next.ShortTag() != "!!null":
				return nil, fmt.Errorf("%s has an invalid value; set it to true or false first", strings.Join(parts[:i+1], "."))
			}
		}
		node = next
	}
	if keepalive && node.Anchor != "" {
		return nil, shared(len(parts))
	}
	return parts, nil
}

// child finds a key of node, ignoring case like the config loader if fold
// is set. merged reports that the key only comes from a YAML merge.
func child(node *yaml.Node, name string, fold bool) (key string, value *yaml.Node, merged bool, err error) {
	if node.Kind != yaml.MappingNode {
		return "", nil, false, nil
	}
	matches := func(key string) bool { return key == name || (fold && strings.EqualFold(key, name)) }
	merges := false
	for i := 0; i+1 < len(node.Content); i += 2 {
		switch k := node.Content[i].Value; {
		case k == "<<":
			merges = true
		case matches(k) && value != nil:
			return "", nil, false, fmt.Errorf("duplicate key %s; repair it with 'term-llm config edit'", name)
		case matches(k):
			key, value = k, node.Content[i+1]
		}
	}
	if value != nil || !merges {
		return key, value, false, nil
	}
	var all map[string]any
	if err := node.Decode(&all); err != nil {
		return "", nil, false, fmt.Errorf("resolve YAML merge: %w", err)
	}
	for k := range all {
		merged = merged || matches(k)
	}
	return "", nil, merged, nil
}

// KeepaliveAlias returns the other key that can hold key's boolean:
// prompt_cache_keepalive is shorthand for its enabled field. It returns "" for
// any other key.
func KeepaliveAlias(key string) string {
	parts := strings.Split(key, ".")
	switch depth := keepaliveDepth(parts); {
	case depth < 0:
		return ""
	case len(parts) == depth+1:
		return key + ".enabled"
	case len(parts) == depth+2 && parts[depth+1] == "enabled":
		return strings.TrimSuffix(key, ".enabled")
	}
	return ""
}
