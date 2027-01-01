# Compatibility policy

Under `go-public-source-v0`, a change is breaking if it can stop a caller's
code from compiling, with a few [exceptions](#exceptions) such as adding a
struct field. Code that still compiles can behave differently at runtime.

## What counts as public API

A package's public API includes its exported declarations and the types a
caller can reach through them: variable types, function parameters and
results, exported fields and methods, and type parameters and constraints.

Even if `New` returns an unexported type, callers can write `New().Close()`
or assign the result to an interface the type implements. Removing `Close`
breaks that call. Callers can't name the type to instantiate it themselves,
so go-surface checks type parameters and constraints only on exported
declarations.

If a public value has type `struct{ hidden }`, callers can't select `hidden`.
They can use the fields and methods it promotes, and compare the enclosing
struct if all its fields are comparable. Adding a second promoted method
with the same name can break an existing call by making it ambiguous.

If your API already returned a dependency's type, removing one of its
methods can break your callers. If the new version exposes that type for
the first time, callers couldn't have relied on the method through your API.

The same distinction applies to parameters and promoted fields in your
package and its dependencies. If `Use` now requires `Close()` as well as
`Read()`, existing calls can break even if the stricter interface was
already embedded elsewhere. A new method with that requirement doesn't
change what existing calls accept.

Use `--compare-imports` (`compare-imports` in the Action) to list
dependency-only changes separately.

## What is checked

- Packages and modules that are added, removed, or renamed.
- Declarations that are added or removed, or that change kind (for example,
  from a function to a variable).
- Changed types and function signatures.
- Added or removed struct fields and methods, including methods with pointer
  receivers and fields or methods promoted from embedded types. For example,
  a promoted field can become ambiguous if another embedded type gains a
  method with the same name.
- Added interface methods, including unexported methods that seal an
  interface, and types that no longer implement an interface.
- Changed constant values.
- Generics: changes to the number of type parameters or the set of types
  their constraints allow.
- Channel direction changes, lost comparability, and widened numeric types.
- Informational changes to the `go` directive, module requirements and
  `replace` directives.

Each change has a stable rule ID, such as `declaration.removed`, and a class:

| Class | Meaning |
| --- | --- |
| `breaking` | Callers' code may no longer compile. |
| `compatible` | Existing code still compiles, apart from the exceptions below. Usually an addition. |
| `informational` | Something outside the API changed, such as the minimum Go version in the `go` directive. |
| `unknown` | go-surface couldn't classify the change. The check is incomplete and exits with code 2. |

go-surface builds on [`apidiff`](https://pkg.go.dev/golang.org/x/exp/apidiff).
If that crashes on a package, the report contains an `unknown` finding for
the package, `apidiff.failed`, along with the changes go-surface found itself.
A known cause is a type that starts to embed `error`, or a struct that stops.

See the [JSON report reference](report.md) for the details each rule reports.

## How changes are matched

go-surface matches declarations by name and Go type identity. An unexported
field or method belongs to the package that declares it. Two packages can
both declare `seal()` without sharing that method.

If the module path changes, for example to `/v2`, packages match by their
place in the module. The new path is one finding (`module.path.changed`).

Adding an interface method usually breaks implementations that lack it.
Like apidiff, go-surface treats the addition as compatible if the interface
already has an unexported method declared in its own package. Other
packages can't declare that method themselves.

For a generic constraint, a new exported method can still reject callers'
types. For example, `struct{ api.T; api.U }` can inherit `seal()` from `T`
but have no unambiguous `M()` if both embedded types provide it. Adding
`M()` to the constraint is therefore breaking. For a new private method,
go-surface checks whether an embedded field or method can make the new
name ambiguous. It also checks that the original private method keeps its
signature and embedding depth. If it can't establish that callers keep
both methods, it reports a narrower constraint.

If all the unexported methods come from other packages, that exception
doesn't apply. For example, with `type I interface{ other.Sealed }`, types
in the other package can implement `I` directly. Adding a method can break
those implementations, so go-surface reports `interface.method.added`.

A type that moves to another package is a different type, even when an alias
such as `type T = other.T` keeps the old name. go-surface reports the move as
breaking (`type.changed`), as apidiff does, although code that uses `T`
usually still compiles.

## Generics

Changing a return type from `*atomic.Pointer[int]` to `*atomic.Pointer[string]`
breaks callers that expect to load a pointer to an integer. The type argument
is part of the signature even though `sync/atomic` hasn't changed.

Widening a type parameter's constraint usually lets callers keep using the
same types. Removing a method or changing its signature at the same time
can still break callers.

Widening can also break type inference. With `func F[T int]()`, Go knows
the type argument for `F()` must be `int`. Widen the constraint to `any`
and that call no longer compiles. go-surface reports a breaking change.

With `func F[T *int](v T)`, Go can also infer the type from the argument
you pass. After widening, some calls still compile but `F(nil)` doesn't.
go-surface can't tell which calls your users make, so it reports `unknown`.
It does the same if widening removes the constraint Go uses to infer another
type argument, such as `S ~[]E` in `func F[S ~[]E, E any](s S)`.

These cases share the rule ID `type.parameter.constraint.widened`. An
`unknown` finding makes the check incomplete and the CLI exits with code 2.

Widening an exported constraint interface is breaking. Generic code may
rely on operations that some of the newly allowed types don't support.

Suppose `F` takes a private `id[int]` and now takes `int`. With
`func A[T, U any]() id[T]`, the call `F(A[int, string]())` stops compiling
and go-surface reports `type.changed`. If `A` returns a struct instead,
go-surface follows the same selectors in both versions. If the parameter
of `F` and the field `A[int, string]().V` both change to `int`, adding a
field `W` of the old type doesn't break the call through `V`.

The producer must accept the same type arguments on both sides. For a
partially explicit call, Go must also infer the arguments after the last
one the caller can write. Inference can break even without a separate
producer: changing `func F[P any](id[P])` to `func F[P any](int)` leaves
Go no way to infer `P` from the argument. A result can help Go infer a
function value's type, but not the type arguments of a direct call.

Go checks generic callers even when nobody can instantiate them. For example,
`func f[U interface{int; string}]() { F(A[int, U]()) }` can compile even
though no concrete type satisfies `U`'s constraint. In contrast, if the
result fixes `T` to `int`, then `int` itself has to satisfy `T`'s constraint.
An exported alias can name a private type, but callers must be able to
write every argument of the alias. If go-surface can't establish whether
callers can still obtain the old instance, it reports `type.changed` as
`unknown`.

Callers can also pass a result to a parameter whose interface they can't
name. When a private generic instance changes, go-surface checks whether
it still implements that interface, including its unexported methods.
Even an unexported field can affect comparability. A method can also
stop accepting a type argument if its constraint depends on the receiver.

For a file selection, go-surface checks uses elsewhere in the package
for context but reports changes only in the selection.

When declarations alone don't show whether a generic type still implements
an interface, go-surface tries a limited set of type arguments. If a case
that used to work now fails, it reports `interface.implementation.lost`.
If it still can't decide, it reports `interface.implementation.unqualified`
and exits with code 2.

If a private field of `Key[T any]` changes from `T` to `[]T`, you can no
longer use `Key[int]` as a map key. go-surface reports `type.comparability.lost`.
For a private type, only instances that callers can obtain count. For example,
if the API returns only `key[[]int]`, it was never a valid map key.
If the new requirements are stricter but the search can't establish whether
an old map key still works, go-surface reports `type.comparability.unqualified`
and marks the check incomplete.

## Exceptions

Like `apidiff` and the [Go 1 compatibility promise](https://go.dev/doc/go1compat),
the policy treats these changes as compatible, although they can break
unusual client code:

- Adding a struct field, which breaks unkeyed struct literals in other
  packages, and changing struct tags.
- Adding a field or method that conflicts with a field or method of the same
  name in a client type that embeds the changed type.
- Widening a numeric underlying type, such as from `int32` to `int64`.
- Changes to size, alignment, or field offsets that code using `unsafe`
  depends on.
- Merging two types into one, which can break a type switch that lists both.

## What is not checked

The comparison covers only the packages, platforms and build tags you select.
It does not check behavior, performance, reflection, serialization formats
or binary compatibility (ABI), so keep running your tests.

Build your callers too. The check can miss breaks that depend on field
order in unkeyed literals or struct conversions, or on client types that
combine their own methods with unexported methods from an embedded type.
It can also miss a type that stops satisfying an unchanged inline constraint
such as `[T interface{ seal() }]`.
