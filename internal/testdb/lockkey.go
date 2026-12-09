package testdb

import "math/rand/v2"

// LockKeyNamespace is the top byte of every advisory-lock key LockKey hands out: 'T' (0x54).
//
// No key of the product carries it (iter-0232 item 30). The product's keys are the cerbix slots
// under 0x6365726269780000 (top byte 0x63: scheduler leadership, migrations, gate maintenance,
// audit retention, the outbox replay) and the file providers' leadership keys, 0x46 << 56 | 56
// hashed bits (top byte 0x46). Each of those packages proves its own range disjoint from this one
// in its tests (store.TestTheTestLockKeysAreOutsideEveryCerbixSlot,
// runtime.TestTheTestLockKeysAreOutsideTheProviderRange).
const LockKeyNamespace int64 = 0x54 << 56

// LockKey returns a fresh advisory-lock key for a test, in LockKeyNamespace. Bits 16–55 are random
// for every call, so two processes that run the same test against one database at the same time
// draw different keys (the same one with probability 2⁻⁴⁰ per pair); the low 16 bits are zero, so
// a test may use key+i for i < 1<<16 as a family of keys that stays in the namespace.
func LockKey() int64 {
	return LockKeyNamespace | int64(rand.Uint64()&0x00FF_FFFF_FFFF_0000)
}

// IsLockKey reports whether k lies in LockKeyNamespace.
func IsLockKey(k int64) bool {
	return k>>56 == LockKeyNamespace>>56
}
