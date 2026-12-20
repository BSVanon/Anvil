// Package limits defines bounds shared by overlay submission and its consumers.
package limits

// MaxSubmitBody caps /submit, /overlay/submit and raw Atomic BEEF for side-car admission.
const MaxSubmitBody int64 = 16 << 20
