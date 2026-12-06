// Package all lists every adapter in adapters/, for the tests that run the
// engine with all of them; the controller links none. infos.go is generated
// from each adapter's process (the Info its main package serves) and
// go.mod's requirements with it: run go generate after adding or removing an
// adapter.
package all

//go:generate go run gen.go
