# Compatibility policy

Under `go-public-source-v0`, a change is breaking if it can stop a caller's
code from compiling. There are a few [exceptions](#exceptions), such as
adding a struct field. Code that still compiles can behave differently at
runtime.

## What counts as public API

A package's public API includes its exported declarations and the types a
caller can reach through them: variable types, function parameters and
results, exported fields and methods, and type parameters and constraints.

Even if `New` returns an unexported type, callers can write `New().Close()`.
Removing `Close` breaks that call. Callers can also assign the result to
an interface the type implements. They can't name the type to instantiate
it themselves, so go-surface checks type parameters and constraints only
on exported declarations.

The same principle applies to dependencies. If your old API returned a
dependency's type, callers could use its methods. Removing one of those
methods can break their code. If your new API exposes the type for the
first time, callers couldn't have relied on that method through your API.

Use `--compare-imports` (`compare-imports` in the Action) to list changes
that affect only dependencies in a separate part of the report.

## What is checked

- Packages and modules that are added, removed, or renamed.
- Declarations that are added or removed, or that change kind (for example,
  from a function to a variable).
- Changed types and function signatures.
- Added or removed struct fields and methods, including methods with pointer
  receivers and fields or methods promoted from embedded types. For example,
  a promoted field can become ambiguous if another embedded type gains a
  method with the same name.
- Interfaces: added methods, added unexported methods (sealing), and types
  that no longer implement an interface.
- Changed constant values.
- Generics: changes to the number of type parameters or the set of types
  their constraints allow.
- Channel direction changes, lost comparability, and widened numeric types.
- Informational changes to the `go` directive, module requirements and
  `replace` directives.

Every change has a stable rule ID, such as `declaration.removed`, and one of
these classes:

| Class | Meaning |
| --- | --- |
| `breaking` | Can break code that uses the API. |
| `compatible` | Does not break code that uses the API, apart from the exceptions below. Usually an addition. |
| `informational` | Not an API change, but worth knowing, such as a raised `go` directive. |
| `unknown` | Could not be classified. The analysis is incomplete and exits with code 2. |

See the [JSON report reference](report.md) for the details each rule reports.

## How changes are matched

go-surface matches declarations by name and Go type identity. An unexported
field or method belongs to the package that declares it. Two packages can
both declare `seal()` without sharing that method.

Adding a method to an interface usually breaks existing implementations
that lack the new method. Like apidiff, go-surface treats the addition as
compatible if the interface already has an unexported method declared in
its own package. Other packages can't declare that method themselves.

The rule changes if all the unexported methods come from other packages.
For example, with `type I interface{ other.Sealed }`, types in the other
package can implement `I` directly. Adding a method can break those
implementations, so go-surface reports `interface.method.added`.

A type that moves to another package is a different type, even when an alias
such as `type T = other.T` keeps the old name. go-surface reports the move as
breaking (`type.changed`), as apidiff does, although code that uses `T`
usually still compiles.

## Generics

Changing a function's return type from `*atomic.Pointer[int]` to
`*atomic.Pointer[string]` breaks callers that expect a pointer to an
integer when they load the value. The type argument is part of the
signature even though `sync/atomic` itself hasn't changed.

Widening a constraint usually preserves compatibility because callers
can still use the same types. If you also remove a method or change its
signature, that change can still break callers.

Some calls rely on Go inferring a type argument from a constraint. Given
`func F[T int]()`, Go can infer the type for `F()` because the only option
is `int`. Widen the constraint to `any` and that call no longer compiles.
go-surface reports the change as breaking.

With `func F[T *int](v T)`, Go can also infer the type from the argument
you pass. After widening the constraint, some calls still compile but
`F(nil)` doesn't. Since go-surface can't tell which calls your users make,
it reports `unknown`. It does the same when Go uses one constraint to infer
another type argument, as with `S ~[]E` in `func F[S ~[]E, E any](s S)`.

All these findings use `type.parameter.constraint.widened`. An `unknown`
finding makes the analysis incomplete and the CLI exits with code 2.

Widening an exported constraint interface is breaking. Generic code that uses
the interface may rely on operations that the larger type set no longer
supports.

Sometimes the declarations alone don't tell you whether a generic type
still implements an interface. go-surface then tries a limited set of type
arguments. If it finds a case that used to work and now fails, it reports
`interface.implementation.lost`. If it still can't decide, it reports
`interface.implementation.unqualified` and exits with code 2.

Type arguments also determine whether you can use a value as a map key.
If a private field of `Key[T any]` changes from `T` to `[]T`, you can no
longer use `Key[int]` as a map key. go-surface reports
`type.comparability.lost` when it finds a case like this. If the new type
has stricter requirements and the search can't determine whether an old
map key still works, go-surface reports `type.comparability.unqualified`
and marks the check incomplete.

## Exceptions

Like [`apidiff`](https://pkg.go.dev/golang.org/x/exp/apidiff) and the
[Go 1 compatibility promise](https://go.dev/doc/go1compat), the policy treats
these changes as compatible, although they can break unusual client code:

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
