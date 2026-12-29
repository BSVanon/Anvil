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

// CodeDeclaredReindexRequired reports a declared index that needs rebuilding.
const CodeDeclaredReindexRequired Code = "declared_reindex_required"

func declaredReindexCheck() Definition {
	def := check("overlay", "overlay.declared_reindex", "at least one declared topic is loaded",
		"warn for each topic that needs reindexing", stringField("topic"))
	def.ReasonCodes = append(def.ReasonCodes, CodeDeclaredReindexRequired)
	return def
}
