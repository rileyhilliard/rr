package config

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type schemaNode struct {
	Ref                  string `json:"$ref"`
	Type                 string
	Definitions          map[string]schemaNode
	Properties           map[string]schemaNode
	AdditionalProperties json.RawMessage
	Items                *schemaNode
	OneOf                []schemaNode
	AllOf                []schemaNode
}

func TestProjectSchemaMatchesConfig(t *testing.T) {
	data, err := os.ReadFile("../../configs/schema.json")
	require.NoError(t, err)
	var root schemaNode
	require.NoError(t, json.Unmarshal(data, &root))

	resolve := func(node schemaNode) schemaNode {
		if len(node.AllOf) == 1 {
			node = node.AllOf[0]
		}
		if node.Ref != "" {
			name := strings.TrimPrefix(node.Ref, "#/definitions/")
			require.Contains(t, root.Definitions, name)
			node = root.Definitions[name]
		}
		return node
	}

	var check func(string, reflect.Type, schemaNode)
	check = func(path string, typ reflect.Type, node schemaNode) {
		t.Helper()
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		node = resolve(node)
		branches := map[string]schemaNode{}
		for _, branch := range node.OneOf {
			branch = resolve(branch)
			branches[branch.Type] = branch
		}
		switch typ {
		case reflect.TypeFor[DependencyItem](), reflect.TypeFor[PullItem](), reflect.TypeFor[ReplacedCommand]():
			assert.Contains(t, branches, "string", path)
			node = branches["object"]
		case reflect.TypeFor[LocalFallbackMode]():
			assert.Contains(t, branches, "boolean", path)
			node = branches["string"]
		case reflect.TypeFor[time.Duration]():
			assert.Contains(t, branches, "number", path)
			assert.Contains(t, branches, "string", path)
			return
		}
		switch typ.Kind() {
		case reflect.Struct:
			assert.Equal(t, "object", node.Type, path)
			assert.JSONEq(t, "false", string(node.AdditionalProperties), path)
			var keys []string
			for i := 0; i < typ.NumField(); i++ {
				field := typ.Field(i)
				key, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
				if key == "-" {
					continue
				}
				keys = append(keys, key)
				if child, ok := node.Properties[key]; ok {
					check(path+"."+key, field.Type, child)
				}
			}
			assert.ElementsMatch(t, keys, slices.Sorted(maps.Keys(node.Properties)), path)
		case reflect.Map:
			assert.Equal(t, "object", node.Type, path)
			var value schemaNode
			require.NoError(t, json.Unmarshal(node.AdditionalProperties, &value), path)
			check(path+".*", typ.Elem(), value)
		case reflect.Slice:
			if assert.Equal(t, "array", node.Type, path) && assert.NotNil(t, node.Items, path) {
				check(path+"[]", typ.Elem(), *node.Items)
			}
		case reflect.String:
			if len(branches) > 0 {
				node = branches["string"]
			}
			assert.Equal(t, "string", node.Type, path)
		case reflect.Bool:
			assert.Equal(t, "boolean", node.Type, path)
		case reflect.Int:
			assert.Equal(t, "integer", node.Type, path)
		default:
			t.Errorf("%s: unsupported Go type %s", path, typ)
		}
	}
	check("Config", reflect.TypeOf(Config{}), root)
}
