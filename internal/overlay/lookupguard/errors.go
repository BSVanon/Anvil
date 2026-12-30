package lookupguard

import "github.com/BSVanon/Anvil/internal/errclass"

var (
	// ErrAdmissionBEEF and ErrAdmissionVout are terminal for built-in callbacks.
	ErrAdmissionBEEF   = &errclass.FixedClass{Class: "lookup_admission_beef", Message: "invalid lookup admission BEEF"}
	ErrAdmissionVout   = &errclass.FixedClass{Class: "lookup_admission_vout", Message: "lookup admission output index out of range"}
	ErrAdmissionScript = &errclass.FixedClass{Class: "lookup_admission_script", Message: "invalid lookup admission script"}
	ErrLookupQuestion  = &errclass.FixedClass{Class: "lookup_question", Message: "invalid lookup question"}
	ErrLookupService   = &errclass.FixedClass{Class: "lookup_service", Message: "lookup service does not match"}
	ErrLookupQuery     = &errclass.FixedClass{Class: "lookup_query", Message: "invalid lookup query"}
	ErrLookupEncoding  = &errclass.FixedClass{Class: "lookup_encoding", Message: "lookup index record could not be encoded"}
)
