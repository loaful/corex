// Package githooks holds the tests of the repository's git hooks in
// .githooks (enabled with git config core.hooksPath .githooks). It has no
// code of its own: the tests run each hook through real git pushes to a
// scratch bare remote.
package githooks
