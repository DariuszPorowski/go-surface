package compat

import (
	"fmt"
	"go/types"
	"regexp"
	"runtime"
	"strings"

	"golang.org/x/exp/apidiff"
)

// comparison holds the two package snapshots being compared.
type comparison struct {
	old, new *types.Package
	modules  Modules
	// Whole-package exposure, including types outside a file selection.
	public, newPublic func() *exposer
	// Uses that survive at the same place in the whole API, even when
	// only one of the declarations involved is selected.
	uses func() *pairedUses
	// How the selection reaches each declaration on either side.
	selectedOld, selectedNew map[string]Access
	// unimportable is set for an internal package that only a dependency uses.
	// Clients reach just what the selected API exposes of it.
	unimportable bool
	// roots lists the paths of the selected packages.
	roots []string
	// likeApidiff makes same ignore what apidiff overlooks (see overlooked).
	likeApidiff bool
	// ignored makes same ignore replaced instances of private generic types if
	// replacedInstance returns one of these classes (see ignoresInstance).
	ignored []Compatibility
	// spelling lists the alias lookups in progress.
	spelling *aliasLookup
	// alone makes usable ignore that Go can infer a type argument from another
	// function.
	alone bool
	// arguments replaces type parameters in counterpart, and abstract any type
	// for which it returns another one.
	arguments map[*types.TypeParam]types.Type
	abstract  func(types.Type) types.Type
	// declared holds the type parameters of the functions or methods whose
	// types same compares. A receiver has separate ones, which also start at
	// index 0.
	declared [2]*types.TypeParamList
	// The enclosing generic function when checking a replaced instance.
	consumer *types.Signature
	// comparing lists the unfinished interface comparisons of same. A method
	// can mention an unnamed interface that embeds the method's own one.
	comparing *interfacePair
}

type interfacePair struct {
	old, new *types.Interface
	outer    *interfacePair
}

// runApidiff returns the changes that apidiff reports, or an error if it
// panics. As of x/exp b60be12c2001, it does if a type starts or a struct stops
// embedding the predeclared error, for example.
func runApidiff(old, new *types.Package) (changes []apidiff.Change, err error) {
	if old == new {
		return nil, nil // Only unsafe is shared; apidiff doesn't support it.
	}
	// Windows puts the exception for a nil dereference on the goroutine's
	// stack. If it doesn't fit, Go ends the process instead of panicking. A
	// frame this large means a stack of at least 128 KiB, with enough room.
	var reserve [64 << 10]byte
	defer runtime.KeepAlive(&reserve)
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("apidiff failed: %v", cause)
		}
	}()
	return apidiff.Changes(old, new).Changes, nil
}

// declarationKindChange matches the upstream "changed from <kind> to <kind>" object-kind message.
var declarationKindChange = regexp.MustCompile(`^changed from (const|var|func|type) to (const|var|func|type)$`)

// translate converts one upstream report entry into a typed event. The
// upstream report exposes only "subject: message" text and a compatibility
// flag, so rule identity comes from its fixed message vocabulary. An entry
// outside that vocabulary keeps upstream's classification under
// apidiff.unclassified rather than being dropped. ok is false if supplement
// reports the change instead: constraints, and methods that types of the
// compared package promote from another package.
func (c comparison) translate(change apidiff.Change) (event Event, ok bool) {
	class := Breaking
	if change.Compatible {
		class = Compatible
	}
	subject, message, _ := strings.Cut(change.Message, ": ")
	base, qualifier, _ := splitDepthZero(subject, ", ")
	event = Event{Compatibility: class, Reason: message, Symbol: base}
	symbol, member, resolved := c.resolve(base)
	// A promoted method that a type lost with an embedded field is reported as
	// "E.M, method set of *T"; T lost the method, while E may still have it.
	if owner, ok := strings.CutPrefix(qualifier, "method set of "); ok {
		owner = strings.TrimPrefix(owner, "*")
		if c.old.Scope().Lookup(owner) != nil {
			symbol, member, resolved = owner, base[strings.LastIndexByte(base, '.')+1:], true
		}
	}
	if resolved {
		event.Symbol, event.Member = symbol, member
		event.OldObject, event.NewObject = c.old.Scope().Lookup(symbol), c.new.Scope().Lookup(symbol)
		var oldMember, newMember bool
		if member != "" {
			event.OldObject, oldMember = memberOf(event.OldObject, member)
			event.NewObject, newMember = memberOf(event.NewObject, member)
		}
		event.Old, event.New = typeText(event.OldObject, c.old), typeText(event.NewObject, c.new)
		// A side without the member has no type for it; its object still
		// locates the declaration that lacks the member.
		if member != "" && !oldMember {
			event.Old = nil
		}
		if member != "" && !newMember {
			event.New = nil
		}
	}
	switch {
	case message == "removed" && member == "":
		event.RuleID = "declaration.removed"
	case message == "removed":
		event.RuleID = removedRule(event.OldObject)
	case message == "added" && !change.Compatible:
		event.RuleID = "interface.method.added"
	case message == "added" && member == "":
		event.RuleID = "declaration.added"
	case message == "added":
		event.RuleID = "member.added"
		switch event.NewObject.(type) {
		case *types.Var:
			event.RuleID = "field.added"
		case *types.Func:
			event.RuleID = "method.added"
		}
	case message == "added unexported method":
		event.RuleID = "interface.sealed"
	case strings.HasPrefix(message, "no longer implements "):
		event.RuleID = "interface.implementation.lost"
		if resolved && member == "" {
			event.Member = strings.TrimPrefix(message, "no longer implements ")
		}
	case message == "changed from func to var" && change.Compatible:
		event.RuleID = "declaration.function-to-variable"
	case declarationKindChange.MatchString(message) && !change.Compatible:
		event.RuleID = "declaration.kind.changed"
	case strings.HasPrefix(message, "value changed from "):
		// The typed rule always carries both exact values; without both
		// constants the change keeps upstream's flag as unclassified.
		event.RuleID = "apidiff.unclassified"
		oldConst, okOld := event.OldObject.(*types.Const)
		newConst, okNew := event.NewObject.(*types.Const)
		if okOld && okNew {
			event.RuleID = "constant.value.changed"
			event.Old, event.New = pointer(oldConst.Val().ExactString()), pointer(newConst.Val().ExactString())
		}
	case message == "old is comparable, new is not":
		event.RuleID = "type.comparability.lost"
	case message == "changed direction":
		event.RuleID = "channel.direction.changed"
	case message == "removed direction":
		event.RuleID = "channel.direction.widened"
	case qualifier == "type parameters", qualifier == "type set", message == "changed constraint breaks type inference":
		return event, false
	case strings.HasPrefix(message, "changed from ") && change.Compatible:
		event.RuleID = "numeric.underlying.widened"
		if name, isType := event.OldObject.(*types.TypeName); !isType || name.IsAlias() {
			return event, false // The constraints of a function, method or alias.
		}
	case strings.HasPrefix(message, "changed from "):
		event.RuleID = "type.changed"
	default:
		event.RuleID = "apidiff.unclassified"
	}
	return event, resolved
}

// removedRule returns the rule for a removed member.
func removedRule(member types.Object) string {
	switch member := member.(type) {
	case *types.Var:
		return "field.removed"
	case *types.Func:
		if pointerReceiver(member) {
			return "method.pointer.removed"
		}
		return "method.value.removed"
	}
	return "member.removed"
}

// resolve maps an upstream subject such as "T", "T.X", "(*T).M", "T[A, B].M"
// or "pkg/path.T" to a package-scope symbol and optional member.
func (c comparison) resolve(subject string) (symbol, member string, ok bool) {
	if strings.HasPrefix(subject, "./") {
		return "", "", false
	}
	head, rest := subject, ""
	if after, ok := strings.CutPrefix(subject, "(*"); ok {
		before, tail, found := splitDepthZero(after, ")")
		if !found {
			return "", "", false
		}
		head, rest = before, strings.TrimPrefix(tail, ".")
	} else if before, after, found := splitDepthZero(subject, "."); found {
		head, rest = before, after
	}
	if index := strings.IndexByte(head, '['); index >= 0 {
		head = head[:index]
	}
	if strings.ContainsAny(head, "/.") {
		return "", "", false
	}
	if c.old.Scope().Lookup(head) == nil && c.new.Scope().Lookup(head) == nil {
		return "", "", false
	}
	return head, rest, true
}

// splitDepthZero cuts s at the first separator outside square brackets.
func splitDepthZero(s, separator string) (string, string, bool) {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
		}
		if depth == 0 && strings.HasPrefix(s[i:], separator) {
			return s[:i], s[i+len(separator):], true
		}
	}
	return s, "", false
}

// memberOf returns the field or method of root called name and true, or root
// and false when root has no such member.
func memberOf(root types.Object, name string) (types.Object, bool) {
	if root == nil {
		return nil, false
	}
	if member, _, _ := types.LookupFieldOrMethod(root.Type(), true, root.Pkg(), name); member != nil {
		return member, true
	}
	return root, false
}

func typeText(object types.Object, pkg *types.Package) *string {
	if object == nil {
		return nil
	}
	return pointer(types.TypeString(object.Type(), types.RelativeTo(pkg)))
}

func pointerReceiver(method *types.Func) bool {
	receiver := method.Signature().Recv()
	if receiver == nil {
		return false
	}
	_, ok := types.Unalias(receiver.Type()).(*types.Pointer)
	return ok
}
