package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"

	"finder.local/backend/internal/policy"
)

func readAdminObject(w http.ResponseWriter, r *http.Request, fields map[string]any) bool {
	var raw json.RawMessage
	if !readJSON(w, r, &raw) {
		return false
	}
	if !utf8.Valid(raw) {
		fail(w, http.StatusBadRequest, "invalid JSON encoding")
		return false
	}
	if err := decodeAdminObject(raw, fields); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

// Explicit field lookup enforces exact names and catches repeated keys in each
// object. A present null is invalid, including for optional fields.
func decodeAdminObject(raw []byte, fields map[string]any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return errors.New("expected a JSON object")
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return errors.New("invalid JSON object")
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("invalid JSON field")
		}
		destination, allowed := fields[key]
		if !allowed {
			return fmt.Errorf("unknown or repeated field %q", key)
		}
		delete(fields, key)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil || bytes.Equal(value, []byte("null")) {
			return fmt.Errorf("invalid field %q", key)
		}
		if err := json.Unmarshal(value, destination); err != nil {
			return fmt.Errorf("invalid field %q: %w", key, err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return errors.New("invalid JSON object")
	}
	return nil
}

type adminScopeInput struct {
	name        string
	path        string
	permissions *adminRightsInput
}

func (s *adminScopeInput) UnmarshalJSON(raw []byte) error {
	return decodeAdminObject(raw, map[string]any{
		"name": &s.name, "scope": &s.path, "permissions": &s.permissions,
	})
}

type adminRightsInput policy.Rights

func (r *adminRightsInput) UnmarshalJSON(raw []byte) error {
	return decodeAdminObject(raw, map[string]any{
		"view": &r.View, "download": &r.Download, "create": &r.Create, "modify": &r.Modify, "delete": &r.Delete,
	})
}

func (a *App) adminScopes(input []adminScopeInput) ([]policy.Scope, error) {
	if input == nil {
		return nil, errors.New("scopes array is required")
	}
	scopes := make([]policy.Scope, 0, len(input))
	seen := make(map[string]bool, len(input))
	for _, entry := range input {
		source := a.sources[entry.name]
		if source == nil {
			return nil, errors.New("unknown scope source")
		}
		if seen[entry.name] {
			return nil, errors.New("scope source appears more than once")
		}
		seen[entry.name] = true
		path, err := policy.CanonicalPath(entry.path)
		if err != nil {
			return nil, err
		}
		if entry.permissions == nil {
			return nil, errors.New("scope permissions are required")
		}
		rights := adminScopeRights(policy.Rights(*entry.permissions).Mask(), source.ReadOnly)
		scopes = append(scopes, policy.Scope{Name: entry.name, Path: path, Permissions: rights})
	}
	return scopes, nil
}
