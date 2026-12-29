package doctor

const lookupIndexIncompleteID = "overlay.lookup_index_incomplete"
const codeLookupIndexIncomplete Code = "lookup_index_incomplete"

func lookupIndexIncompleteCheck() Definition {
	def := check("overlay", lookupIndexIncompleteID, "overlay runtime state is available",
		"warn when a built-in lookup index may be incomplete")
	def.Optional = true
	def.ReasonCodes = append(def.ReasonCodes, codeLookupIndexIncomplete)
	return def
}

func LookupIndexWarnings(incomplete bool) []Result {
	if !incomplete {
		return nil
	}
	return []Result{{ID: lookupIndexIncompleteID, Status: StatusWarn, Code: codeLookupIndexIncomplete,
		Summary: "a built-in lookup index may be incomplete"}}
}
