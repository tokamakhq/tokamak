// A SEPARATE MODULE, deliberately — the same reasoning as fakestripe's.
//
// fakeairwallex is development scaffolding, and a module boundary is the
// cheapest way to make that structural rather than advisory: it is not in any
// service's dependency graph, so no service binary can link it, and it has no
// dependencies of its own beyond the standard library, so it cannot drag a
// package into a service module either.
module tokamak/devtools/fakeairwallex

go 1.25

toolchain go1.26.11
