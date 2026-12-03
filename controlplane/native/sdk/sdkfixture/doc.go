// Package sdkfixture holds the Go views of the SDK fixture modules'
// configurations, which the build generates from the DWARF of their layout
// target.
//
// With the Rust fixtures enabled (meson option sdk_rust_fixtures), make
// native-layout builds the layout target bindings/rust/yanet-sdk-fixture-layout
// with the plugins' profile and target and runs shmgen on it, which writes
// the views into zz_layout_<arch>.go, with a test of their sizes and
// offsets in zz_layout_<arch>_test.go. Neither file is committed. The Rust
// types that mirror C structures take the C views of the layout package.
//
// The native builders of the fixture modules' configurations and objects,
// the state object's queries and the stash's published reads name those
// views, so their files build only under the sdk_rust_fixtures tag, which
// the Makefile passes where the build generates the views.
package sdkfixture
