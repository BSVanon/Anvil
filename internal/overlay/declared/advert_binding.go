package declared

import "encoding/json"

// AdvertBinding recovers the name pair from a declaration that the loader
// refused. Only the file that would belong to this manager can bind its
// service. The names are validated independently of the refused rules.
func AdvertBinding(dir, manager string) string {
	if !IsManagerName(manager) {
		return ""
	}
	data, _, err := readDeclarationFile(dir, manager+".json", loadHooks{})
	if err != nil || scanJSON(data) != nil {
		return ""
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return ""
	}
	var declaredManager, service string
	if json.Unmarshal(fields["manager"], &declaredManager) != nil || declaredManager != manager ||
		json.Unmarshal(fields["service"], &service) != nil || !IsServiceName(service) {
		return ""
	}
	return service
}
