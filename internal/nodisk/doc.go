// Package nodisk holds one test: the runtime must not write application data to
// local disk. See docs/STORAGE_DESIGN.md ("The rule"). The package has no code;
// the test scans the Go sources under cmd/ and internal/ and fails the build when
// one of them can create or write a file.
package nodisk
