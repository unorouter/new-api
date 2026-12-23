package model

import (
	"regexp"
	"strings"
)

var (
	signupSourcePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,95}$`)
	signupLandingPattern = regexp.MustCompile(`^/[A-Za-z0-9._~%:@/-]{0,127}$`)
)

// SignupOrigin is the website or campaign that brought a new account and the first
// page it opened. Never a full referring address, a query or anything per visitor.
type SignupOrigin struct {
	Source  string `json:"source,omitempty"`
	Landing string `json:"landing,omitempty"`
}

// NewSignupOrigin drops whatever does not fit: a bad value must never block a signup.
func NewSignupOrigin(source string, landing string) SignupOrigin {
	origin := SignupOrigin{Source: strings.ToLower(strings.TrimSpace(source)), Landing: strings.TrimSpace(landing)}
	if !signupSourcePattern.MatchString(origin.Source) {
		origin.Source = ""
	}
	if !signupLandingPattern.MatchString(origin.Landing) {
		origin.Landing = ""
	}
	return origin
}

func (user *User) SetSignupOrigin(origin SignupOrigin) {
	user.SignupSource = origin.Source
	user.SignupLanding = origin.Landing
}
