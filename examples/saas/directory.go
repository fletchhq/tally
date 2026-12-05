package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/tally"
)

// The demo directory: a real app loads users and teams from its database.
// Teams are the billable entity.

type user struct {
	ID    string
	Name  string
	Team  string
	Staff bool
}

type team struct {
	ID    string
	Name  string
	Email string
}

func (t team) BillableRef() tally.BillableRef { return tally.Ref("team", t.ID) }
func (t team) BillingEmail() string           { return t.Email }
func (t team) BillingName() string            { return t.Name }

var users = map[string]user{
	"ada":  {ID: "ada", Name: "Ada Marsh", Team: "northside"},
	"bob":  {ID: "bob", Name: "Bob Pike", Team: "granite"},
	"opal": {ID: "opal", Name: "Opal Reyes", Staff: true},
}

var teams = map[string]team{
	"northside": {ID: "northside", Name: "Northside Realty", Email: "billing@northside.test"},
	"granite":   {ID: "granite", Name: "Granite Peak Group", Email: "ap@granite.test"},
}

func resolveTeam(_ context.Context, ref tally.BillableRef) (tally.Billable, error) {
	t, ok := teams[ref.ID]
	if !ok {
		return nil, tally.ErrNotFound
	}
	return t, nil
}

type userKey struct{}

func currentUser(ctx context.Context) (user, bool) {
	u, ok := ctx.Value(userKey{}).(user)
	return u, ok
}

// authorizeTeam lets members manage their own team's billing.
func authorizeTeam(ctx context.Context, ref tally.BillableRef) error {
	u, ok := currentUser(ctx)
	if !ok || u.Team == "" || u.Team != ref.ID {
		return errors.New("not a member of this team")
	}
	return nil
}

// teamOf is the billable of a request, for the tally guards.
func teamOf(r *http.Request) (tally.BillableRef, bool) {
	u, ok := currentUser(r.Context())
	if !ok || u.Team == "" {
		return tally.BillableRef{}, false
	}
	return tally.Ref("team", u.Team), true
}

// withUser puts the authenticated directory user in the request context.
func withUser(a auth.Authenticator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, err := a.Authenticate(r); err == nil {
			if u, ok := users[id]; ok {
				r = r.WithContext(context.WithValue(r.Context(), userKey{}, u))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// adminRoles gives staff the whole billing plugin.
var adminRoles = []rbac.Role{{Name: "billing-admin", Permissions: []rbac.Permission{"*"}}}

func adminSubject(_ context.Context, id string) (rbac.Subject, error) {
	if u, ok := users[id]; ok && u.Staff {
		return rbac.Subject{ID: id, Roles: []string{"billing-admin"}}, nil
	}
	return rbac.Subject{ID: id}, nil
}

const sessionCookie = "saas_user"

// cookieAuth is the demo sign-in: a cookie holding the user ID and its
// HMAC. Replace it with fletch/auth sessions in a real app.
type cookieAuth struct{ secret []byte }

func (c cookieAuth) sign(id string) string {
	m := hmac.New(sha256.New, c.secret)
	m.Write([]byte(id))
	return id + "." + hex.EncodeToString(m.Sum(nil))
}

func (c cookieAuth) Authenticate(r *http.Request) (string, error) {
	ck, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", auth.ErrUnauthenticated
	}
	id, _, _ := strings.Cut(ck.Value, ".")
	if !hmac.Equal([]byte(c.sign(id)), []byte(ck.Value)) {
		return "", auth.ErrUnauthenticated
	}
	return id, nil
}

func (cookieAuth) Describe() auth.Description { return auth.Description{Provider: "saas-demo-cookie"} }
