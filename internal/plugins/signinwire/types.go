// Package signinwire defines the server-side sign-in plugin wire contract.
// Keep the types in sync with sdk/go/signin.go.
package signinwire

// SignInVerifyRequest carries credentials for one sign-in. Never record them.
type SignInVerifyRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// SignInLookupRequest checks a previously verified, immutable account ID.
type SignInLookupRequest struct {
	ExternalID string `json:"externalId"`
}

// SignInFindRequest finds one unambiguous account by its exact login name.
type SignInFindRequest struct {
	Username string `json:"username"`
}

type SignInGroup struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SignInIdentity reports current access and effective group memberships.
type SignInIdentity struct {
	Active      bool          `json:"active"`
	ExternalID  string        `json:"externalId,omitempty"`
	DisplayName string        `json:"displayName,omitempty"`
	Email       string        `json:"email,omitempty"`
	Groups      []SignInGroup `json:"groups,omitempty"`
}
