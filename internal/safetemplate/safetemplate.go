// Package safetemplate fills in the small Go templates that come from places
// the operator does not trust: a repository's stack file and a Project's
// settings. A template there can only name values, compare them and pick
// between them. It cannot loop, format with a width, call another template
// or produce more than a bounded amount of text, so filling one in always
// takes little time and little memory.
package safetemplate

import (
	"errors"
	"fmt"
	"strings"
	"text/template"
	"text/template/parse"
)

const (
	// MaxTemplateBytes is the longest template that is accepted.
	MaxTemplateBytes = 16 << 10
	// MaxOutputBytes is the longest text one template may produce.
	MaxOutputBytes = 32 << 10
)

// allowed are the only functions a template may call.
var allowed = map[string]bool{
	"index": true, "len": true,
	"eq": true, "ne": true, "lt": true, "le": true, "gt": true, "ge": true,
	"and": true, "or": true, "not": true,
}

// ErrTooLong is returned, wrapped, when a template or its output is over the limit.
var ErrTooLong = errors.New("too long")

// Execute fills in text with data. A value the template names that does not
// exist is an error rather than an empty string.
func Execute(text string, data any) (string, error) {
	if !strings.Contains(text, "{{") {
		if len(text) > MaxOutputBytes {
			return "", fmt.Errorf("the value is %w: %d bytes, the limit is %d", ErrTooLong, len(text), MaxOutputBytes)
		}
		return text, nil
	}
	if len(text) > MaxTemplateBytes {
		return "", fmt.Errorf("the template is %w: %d bytes, the limit is %d", ErrTooLong, len(text), MaxTemplateBytes)
	}
	tmpl, err := template.New("").Option("missingkey=error").Parse(text)
	if err != nil {
		return "", fmt.Errorf("invalid template: %s", strings.TrimPrefix(err.Error(), "template: :"))
	}
	for _, defined := range tmpl.Templates() {
		if defined.Name() != "" {
			return "", errors.New("invalid template: templates cannot define other templates")
		}
	}
	if tmpl.Tree == nil || tmpl.Tree.Root == nil {
		return "", nil
	}
	if err := check(tmpl.Tree.Root); err != nil {
		return "", fmt.Errorf("invalid template: %w", err)
	}
	out := &limited{limit: MaxOutputBytes}
	if err := tmpl.Execute(out, data); err != nil {
		if out.over {
			return "", fmt.Errorf("the template's result is %w: the limit is %d bytes", ErrTooLong, MaxOutputBytes)
		}
		msg := err.Error()
		if i := strings.Index(msg, "error calling "); i >= 0 {
			msg = msg[i:]
		} else if i := strings.LastIndex(msg, ">: "); i >= 0 {
			msg = msg[i+3:]
		}
		return "", fmt.Errorf("template cannot be filled in: %s", msg)
	}
	return out.b.String(), nil
}

// check walks a parsed template and refuses everything that could make it
// run long or grow large: loops, other templates and all but a few functions.
func check(node parse.Node) error {
	switch n := node.(type) {
	case nil:
		return nil
	case *parse.ListNode:
		if n == nil {
			return nil
		}
		for _, child := range n.Nodes {
			if err := check(child); err != nil {
				return err
			}
		}
	case *parse.ActionNode:
		return check(n.Pipe)
	case *parse.PipeNode:
		if n == nil {
			return nil
		}
		for _, command := range n.Cmds {
			if err := check(command); err != nil {
				return err
			}
		}
	case *parse.CommandNode:
		for _, arg := range n.Args {
			if err := check(arg); err != nil {
				return err
			}
		}
	case *parse.IdentifierNode:
		if !allowed[n.Ident] {
			return fmt.Errorf("the function %q cannot be used here; a template can name values and use index, len, eq, ne, lt, le, gt, ge, and, or, not", n.Ident)
		}
	case *parse.ChainNode:
		return check(n.Node)
	case *parse.IfNode:
		return checkBranch(&n.BranchNode)
	case *parse.WithNode:
		return checkBranch(&n.BranchNode)
	case *parse.RangeNode:
		return errors.New("range cannot be used here: templates cannot loop")
	case *parse.TemplateNode:
		return errors.New("templates cannot call other templates")
	case *parse.BreakNode, *parse.ContinueNode:
		return errors.New("templates cannot loop")
	case *parse.TextNode, *parse.FieldNode, *parse.VariableNode, *parse.DotNode, *parse.NilNode,
		*parse.BoolNode, *parse.NumberNode, *parse.StringNode, *parse.CommentNode:
	default:
		return fmt.Errorf("%q cannot be used here", node.String())
	}
	return nil
}

func checkBranch(b *parse.BranchNode) error {
	if err := check(b.Pipe); err != nil {
		return err
	}
	if err := check(b.List); err != nil {
		return err
	}
	if b.ElseList != nil {
		return check(b.ElseList)
	}
	return nil
}

// limited is a writer that refuses to hold more than limit bytes.
type limited struct {
	b     strings.Builder
	limit int
	over  bool
}

func (l *limited) Write(p []byte) (int, error) {
	if l.b.Len()+len(p) > l.limit {
		l.over = true
		return 0, ErrTooLong
	}
	return l.b.Write(p)
}
