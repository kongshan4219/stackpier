package driver

import (
	"io"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Only locate inputs the config loader can open. Do not implement Compose
// interpolation, extends, normalization, service selection, or list merging.
// Follow << at each relevant mapping (including shadowed alternatives), but
// leave the merges and Compose tags themselves for the native loader.
type candidateRef struct {
	kind string
	node *yaml.Node
}
type candidateDoc struct {
	root      *yaml.Node
	refs      []candidateRef
	rewritten bool // do not pass the original input to Compose
}

func unsupportedCandidate(msg string) error {
	return validationError("spec.compose_yaml", "unsupported_candidate_input", msg)
}

const candidateMaxBytes = 4 << 20

func parseCandidate(raw, source string) (*candidateDoc, error) {
	if len(raw) > candidateMaxBytes {
		return nil, unsupportedCandidate("candidate YAML exceeds the private view limit")
	}
	dec := yaml.NewDecoder(strings.NewReader(raw))
	var doc, extra yaml.Node
	if dec.Decode(&doc) != nil || len(doc.Content) != 1 {
		return nil, invalidComposeConfig()
	}
	if dec.Decode(&extra) != io.EOF {
		return nil, unsupportedCandidate("candidate inputs must contain one YAML document per file")
	}
	// Detach aliases per use: a shared scalar can simultaneously be an env_file,
	// an extends.file and an ordinary label. Never concretize its anchor in place.
	count, size := 0, 0
	rewritten := false
	var copyNode func(*yaml.Node, int, bool) (*yaml.Node, error)
	copyNode = func(n *yaml.Node, depth int, overridden bool) (*yaml.Node, error) {
		count++
		size += len(n.Value)
		if depth > 128 || count > 100000 || size > candidateMaxBytes {
			return nil, unsupportedCandidate("candidate YAML alias or nesting limit exceeded")
		}
		if n.Kind == yaml.AliasNode {
			rewritten = true
			return copyNode(n.Alias, depth+1, overridden)
		}
		if overridden && (n.Tag == "!reset" || n.Tag == "!override") {
			return nil, unsupportedCandidate("nested Compose tags under !override are not supported in a candidate")
		}
		if n.Tag == "!reset" {
			// The ignored value must never become a file reference, even with a
			// client whose tag handling differs. Retain the reset at this site.
			rewritten = true
			return &yaml.Node{Kind: yaml.SequenceNode, Tag: "!reset"}, nil
		}
		c := *n
		c.Content = nil
		c.Anchor = ""
		c.HeadComment = ""
		c.LineComment = ""
		c.FootComment = ""
		for _, v := range n.Content {
			child, err := copyNode(v, depth+1, overridden || n.Tag == "!override")
			if err != nil {
				return nil, err
			}
			c.Content = append(c.Content, child)
		}
		return &c, nil
	}
	root, err := copyNode(doc.Content[0], 0, false)
	if err != nil {
		return nil, err
	}
	d := &candidateDoc{root: root, rewritten: rewritten}
	err = candidateFields(root, func(k string, v *yaml.Node) error {
		switch k {
		case "include":
			if source != "root" || v.Kind != yaml.SequenceNode {
				return unsupportedCandidate("only top-level short-form local include entries are supported in a candidate")
			}
			for _, entry := range v.Content {
				if err := d.ref("include", entry); err != nil {
					return err
				}
			}
		case "configs", "secrets":
			if source == "extends" {
				return nil
			} // not imported by extends
			return candidateFields(v, func(_ string, resource *yaml.Node) error {
				return candidateFields(resource, func(field string, value *yaml.Node) error {
					if field == "file" {
						return d.ref("resource", value)
					}
					return nil
				})
			})
		case "services":
			return candidateFields(v, func(_ string, svc *yaml.Node) error { return d.service(svc, source) })
		}
		return nil
	})
	return d, err
}

func candidateFields(n *yaml.Node, visit func(string, *yaml.Node) error) error {
	if n.Kind != yaml.MappingNode {
		return invalidComposeConfig()
	}
	keys := map[string]bool{}
	for i := 0; i < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode || keys[k.Value] {
			return invalidComposeConfig()
		}
		keys[k.Value] = true
		if k.ShortTag() != "!!str" && !(k.ShortTag() == "!!merge" && k.Value == "<<") {
			return unsupportedCandidate("candidate field names must be plain string keys")
		}
		if v.Tag == "!reset" {
			continue
		}
		if k.ShortTag() == "!!merge" {
			list := []*yaml.Node{v}
			if v.Kind == yaml.SequenceNode {
				list = v.Content
			}
			for _, m := range list {
				if err := candidateFields(m, visit); err != nil {
					return err
				}
			}
			continue
		}
		if err := visit(k.Value, v); err != nil {
			return err
		}
	}
	return nil
}
func (d *candidateDoc) ref(kind string, n *yaml.Node) error {
	if n.Tag == "!reset" {
		return nil
	}
	if n.Kind != yaml.ScalarNode || (n.ShortTag() != "!!str" && n.Tag != "!override") {
		return unsupportedCandidate("candidate file references must be single path strings")
	}
	if len(d.refs) >= 1024 {
		return unsupportedCandidate("too many file reference sites in candidate YAML")
	}
	d.refs = append(d.refs, candidateRef{kind, n})
	return nil
}
func (d *candidateDoc) service(s *yaml.Node, source string) error {
	return candidateFields(s, func(k string, v *yaml.Node) error {
		switch k {
		case "env_file", "label_file":
			items := []*yaml.Node{v}
			if v.Kind == yaml.SequenceNode {
				items = v.Content
			}
			for _, n := range items {
				if n.Tag == "!reset" {
					continue
				}
				if k == "env_file" && n.Kind == yaml.MappingNode {
					if err := candidateFields(n, func(key string, val *yaml.Node) error {
						if key == "path" {
							return d.ref(k, val)
						}
						if key != "required" && key != "format" {
							return unsupportedCandidate("unknown candidate env_file option")
						}
						return nil
					}); err != nil {
						return err
					}
				} else if err := d.ref(k, n); err != nil {
					return err
				}
			}
		case "extends":
			if v.Kind != yaml.MappingNode {
				return nil
			}
			return candidateFields(v, func(key string, n *yaml.Node) error {
				if key == "file" {
					if source != "root" {
						return unsupportedCandidate("nested candidate file imports are not supported")
					}
					return d.ref("extends", n)
				}
				return nil
			})
		default:
			// An external base lives in staging. Reject fields whose relative paths
			// could be silently rebased there. Unlike include, extends has no explicit
			// project_directory. Local same-file inheritance has no such restriction.
			if source == "extends" && !strings.HasPrefix(k, "x-") {
				switch k {
				case "image", "command", "entrypoint", "environment", "labels", "profiles":
				default:
					return unsupportedCandidate("candidate extends.file base has fields outside the supported image, command, environment, labels, profiles and inheritance subset")
				}
			}
		}
		return nil
	})
}

func candidateLiteral(n *yaml.Node, p string) {
	n.Value = strings.ReplaceAll(p, "$", "$$")
	if n.Tag != "!override" {
		n.Tag = "!!str"
	}
	n.Style = yaml.DoubleQuotedStyle
}
