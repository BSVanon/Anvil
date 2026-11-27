package main

import (
	"log"

	"github.com/BSVanon/Anvil/internal/config"
)

// headerRulesOffWarning is the startup warning, and doctor's Config line, for
// a node whose header rules run in observe mode.
const headerRulesOffWarning = "header rules in observe mode ([bsv] header_rules_enforce = false): " +
	"a header that breaks the proof-of-work limit, the checkpoint or the difficulty floor is kept " +
	"and counted under headers.rules in /status instead of rejected; remove the setting once the cause is found"

// applyHeaderRules sets the header store's rule mode from [bsv]
// header_rules_enforce, and warns once, at startup, when the rules are off.
func applyHeaderRules(store interface{ SetRulesEnforced(bool) }, bsv config.BSVConfig) {
	store.SetRulesEnforced(bsv.HeaderRulesEnforce)
	if !bsv.HeaderRulesEnforce {
		log.Printf("WARNING: %s", headerRulesOffWarning)
	}
}
