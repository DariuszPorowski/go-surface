# Compatibility policy

Under `go-public-source-v0`, a change is breaking if it can stop a caller's
code from compiling. The [exceptions](#exceptions) cover changes such as
adding a struct field. A compatible result says nothing about runtime
behavior.

## What counts as public API

A package's public API includes its exported declarations and the types a
caller can reach through them: variable types, function parameters and
results, exported fields and methods, and type parameters and constraints.

For example, `New` can return an unexported type and callers can still write
`New().Close()`. Removing `Close` can break them. The interfaces that type
implements matter too. Callers cannot name the type to instantiate it, so
go-surface applies type-parameter and constraint rules to exported
declarations only.

Changes in a dependency count as your API changes when your API exposes them,
for example when an exported function returns a type from the dependency. With
`--compare-imports` (`compare-imports` in the Action), other API changes of
dependencies are listed separately as dependency-only changes.

## What is checked

- Packages and modules that are added, removed, or renamed.
- Declarations that are added or removed, or that change kind (for example,
  from a function to a variable).
- Changed types and function signatures.
- Struct fields and methods that are added or removed, including methods of
  pointer receivers and methods promoted from embedded fields.
- Interfaces: added methods, added unexported methods (sealing), and types
  that no longer implement an interface.
- Changed constant values.
- Generics: changed type-parameter counts, and narrowed, widened or changed
  constraints.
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

Adding a method to an interface is breaking, because other packages' types
stop implementing it. Like apidiff, go-surface accepts the addition when the
interface has an unexported method of its own package, since only that
package can implement it. When every unexported method comes from another
package, as in `type I interface{ other.Sealed }`, that package's types can
implement `I`, so adding a method is breaking (`interface.method.added`).

A type that moves to another package is a different type, even when an alias
such as `type T = other.T` keeps the old name. go-surface reports the move as
breaking (`type.changed`), as apidiff does, although code that uses `T`
usually still compiles.

## Generics

Widening a type-parameter constraint usually allows callers to pass more
types. This is compatible for generic types and for most function
constraints.

Go can also infer a function's type argument from a constraint. With
`func F[T int]()`, the call `F()` infers `int`. Widening the constraint to
`any` breaks that call, so go-surface reports it as breaking. If the type
argument can also come from the call's arguments, as in `func F[T *int](v T)`,
some calls still compile and others, such as `F(nil)`, do not. go-surface
cannot tell which calls exist, so it reports `unknown`. The same applies to
widening a constraint that infers another type argument, such as `S ~[]E` in
`func F[S ~[]E, E any](s S)`. Each of these findings has the rule
`type.parameter.constraint.widened`. An `unknown` finding makes the analysis
incomplete, so it exits with code 2.

Widening an exported constraint interface is breaking. Generic code that uses
the interface may rely on operations that the larger type set no longer
supports.

go-surface checks a limited set of type arguments when it cannot decide a
generic interface implementation from the declarations alone. If it finds
an implementation that no longer works, it reports
`interface.implementation.lost`. If it cannot decide, it reports
`interface.implementation.unqualified` and exits with code 2.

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
