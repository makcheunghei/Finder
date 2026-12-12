package app

import (
	"encoding/json"
	"time"
)

const mcpCursorLifetime = 5 * time.Minute

type mcpCursorClaims struct {
	Binding  string
	Revision string
	Offset   int
	Expires  int64
}

func mcpCursorBinding(grant mcpGrant, filter any) (string, error) {
	data, err := json.Marshal(struct {
		Grant, Actor string
		Admin        bool
		Scopes       map[string]bool
		Filter       any
	}{grant.ID, grant.Actor.UserID, grant.Actor.Admin, grant.Scopes, filter})
	if err != nil {
		return "", err
	}
	return digest(data), nil
}

// A caller supplies its canonical filter and result revision. It must check
// current authorization before collecting the data from which it derives them.
func (a *App) mcpEncodeCursor(grant mcpGrant, purpose string, filter any, revision string, offset int) (string, error) {
	binding, err := mcpCursorBinding(grant, filter)
	if err != nil {
		return "", err
	}
	return a.sealPreview("mcp-cursor/"+purpose, mcpCursorClaims{
		Binding: binding, Revision: revision, Offset: offset,
		Expires: a.clock().Add(mcpCursorLifetime).Unix(),
	})
}

func (a *App) mcpOpenCursor(grant mcpGrant, purpose string, filter any, token string) (mcpCursorClaims, error) {
	if token == "" {
		return mcpCursorClaims{}, nil
	}
	binding, err := mcpCursorBinding(grant, filter)
	if err != nil {
		return mcpCursorClaims{}, err
	}
	var cursor mcpCursorClaims
	if !a.openPreview("mcp-cursor/"+purpose, token, &cursor) ||
		cursor.Binding != binding || cursor.Expires <= a.clock().Unix() || cursor.Offset <= 0 {
		return mcpCursorClaims{}, mcpCursorExpired()
	}
	return cursor, nil
}

func (a *App) mcpDecodeCursor(grant mcpGrant, purpose string, filter any, revision, token string) (int, error) {
	cursor, err := a.mcpOpenCursor(grant, purpose, filter, token)
	if err != nil {
		return 0, err
	}
	if cursor.Offset != 0 && cursor.Revision != revision {
		return 0, mcpCursorExpired()
	}
	return cursor.Offset, nil
}

func mcpCursorExpired() error {
	return mcpErr("CURSOR_EXPIRED", "Start again from the first page.")
}
