//go:build linux && (amd64 || arm64)

// Package cpconfig builds, publishes, deletes and frees YANET module
// configurations and objects from Go without cgo, as
// lib/controlplane/config does.
//
// Configurations, the generations that publish them, every worker's
// execution contexts and counter storages are laid out and hashed as C
// does, so C reads, carries on and frees what Go builds. An object takes
// an execution context only while a module configuration of the
// generation links it, and a function or a pipeline only while the
// contexts' walk from the devices reaches it, and deleting one nothing
// reaches builds nothing while no reader pins the generation, as in C.
// A failed build frees what it built as C's error paths do, with
// the frees a generation's teardown uses, and publishes nothing; the
// configurations it linked stay linked, as C leaves them. Locks follow
// C's order: the configuration lock, under it the publication lock for
// the swap of a publish or for a delete that takes what nothing reaches
// out of the published generation, the agent lock briefly, then the
// allocators' locks, each taken by its own allocation or free, so none
// is held while another is taken.
package cpconfig
