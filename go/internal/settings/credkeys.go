package settings

import "sort"

// CredentialLikePaths returns, sorted, the path of every credential-like key
// at any depth of v (embed_input.credential_paths: "api_key", "token",
// "x-api-key", "*_secret", camelCase "apiKey", ...). It is the rule the
// extra-body settings are held to, for other JSON a request could carry
// (a registered model's params).
func CredentialLikePaths(v any) []string {
	p := credentialPaths(v, "")
	sort.Strings(p)
	return p
}
