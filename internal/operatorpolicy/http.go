package operatorpolicy

import (
	"encoding/json"
	"net/http"
)

// AdmitHTTP writes a policy denial and reports whether the handler may proceed.
func (p Policy) AdmitHTTP(w http.ResponseWriter, capability string) bool {
	if err := p.Require(capability); err != nil {
		DenyHTTP(w, err.Error())
		return false
	}
	return true
}

func DenyHTTP(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": "operator_policy", "message": message},
	})
}
