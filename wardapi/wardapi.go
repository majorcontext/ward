// Package wardapi holds the wire types of the ward HTTP API that a caller and the server share: the land request, the land
// view and the error body with its codes.
package wardapi

import "go.majorcontext.com/motte/api"

// Code is the code of an error. It is the same text in an error body and in the error of a failed land.
type Code string

const (
	CodeUnauthorized     Code = "unauthorized"
	CodeForbidden        Code = "forbidden"
	CodeNotFound         Code = "not_found"
	CodeInvalidBody      Code = "invalid_body"
	CodeMethodNotAllowed Code = "method_not_allowed"
	CodeInternal         Code = "internal_error"
	CodeLandConflict     Code = "land_conflict"
	CodeLandInvalid      Code = "land_invalid"
	CodeRefNotAllowed    Code = "ref_not_allowed"
	CodeRequiredMissing  Code = "required_check_missing"
	CodeReservedPath     Code = "reserved_path"
	CodeLandIDInUse      Code = "land_id_in_use"
	CodeTooManyLands     Code = "too_many_lands"
	CodeTooManyRequests  Code = "too_many_requests"
	CodeLandTimeout      Code = "land_timeout"
	CodeLandCanceled     Code = "land_canceled"
	CodeKeyRevoked       Code = "key_revoked"
	CodeLeaseLost        Code = "lease_lost"
	CodeKeyExists        Code = "key_exists"
	CodeCheckFailed      Code = "check_failed"
	CodeLandStale        Code = "land_stale"
	CodeHomeElsewhere    Code = "home_elsewhere"
	// CodeHomeUnknown and CodeHomeUnavailable can pass with a repeat. CodeHomeRefused needs an operator.
	CodeHomeUnknown     Code = "home_unknown"
	CodeHomeUnavailable Code = "home_unavailable"
	// CodeRevokeNotInForce passes with a repeat of the revoke.
	CodeRevokeNotInForce Code = "revoke_not_in_force"
	CodeHomeRefused      Code = "home_refused"
)

// Error is the error of a response and the error of a land that failed.
type Error struct {
	Code    Code           `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

// ErrorBody is the body of every error response.
type ErrorBody struct {
	Error Error `json:"error"`
}

// LandState is the state of a land.
type LandState string

const (
	LandQueued   LandState = "queued"
	LandChecking LandState = "checking"
	LandLanding  LandState = "landing"
	LandLanded   LandState = "landed"
	LandFailed   LandState = "failed"
)

// Ended reports whether the land has ended.
func (s LandState) Ended() bool { return s == LandLanded || s == LandFailed }

// CheckStatus is the state of one check for one tree.
type CheckStatus string

const (
	CheckPending CheckStatus = "pending"
	CheckPass    CheckStatus = "pass"
	CheckFail    CheckStatus = "fail"
	CheckFlaky   CheckStatus = "flaky"
	CheckWaived  CheckStatus = "waived"
)

// LandCheck is one required check of a land and its status. An empty Tree means that an earlier release judged the land and
// recorded none, so View and Reused say nothing then.
type LandCheck struct {
	Name      string      `json:"name"`
	State     CheckStatus `json:"state"`
	Until     string      `json:"until,omitempty"`
	Tree      string      `json:"tree,omitempty"`
	View      bool        `json:"view,omitempty"`
	RequestID string      `json:"request_id,omitempty"`
	Reused    bool        `json:"reused,omitempty"`
}

// LandRequest is the body of POST /v1/lands.
type LandRequest struct {
	ID     string `json:"id,omitempty"`
	Repo   string `json:"repo"`
	Ref    string `json:"ref"`
	Branch string `json:"branch"`
	// Base is the commit that the branch was built on: the merge base of the branch and the ref, which the caller finds
	// with git from its own history.
	Base string `json:"base,omitempty"`
	// Head is the commit that the branch must have when ward reads it, so the land holds what the caller saw.
	Head         string `json:"head,omitempty"`
	DeleteBranch bool   `json:"delete_branch"`
}

type LandList struct {
	Items  []Land `json:"items"`
	Cursor string `json:"cursor,omitempty"`
}

type CheckRun struct {
	RequestID  string `json:"request_id"`
	Check      string `json:"check"`
	Key        string `json:"key"`
	Tree       string `json:"tree"`
	Commit     string `json:"commit"`
	Base       string `json:"base"`
	BaseTree   string `json:"base_tree"`
	Env        string `json:"env"`
	State      string `json:"state"`
	Status     string `json:"status"`
	Summary    string `json:"summary"`
	LogURL     string `json:"log_url"`
	AcceptedAt string `json:"accepted_at"`
	ClosedAt   string `json:"closed_at"`
}

type CheckRunList struct {
	Items  []CheckRun `json:"items"`
	Cursor string     `json:"cursor,omitempty"`
}

// Land is the view of a land that the API answers.
type Land struct {
	ID     string    `json:"id"`
	Repo   string    `json:"repo"`
	Ref    string    `json:"ref"`
	Branch string    `json:"branch"`
	State  LandState `json:"state"`
	// LandsBefore is set only for a queued land, in the answers about one land.
	LandsBefore   *int               `json:"lands_before,omitempty"`
	Tree          string             `json:"tree"`
	Checks        []LandCheck        `json:"checks"`
	Tip           string             `json:"tip"`
	Generation    int64              `json:"generation"`
	FastForward   bool               `json:"fast_forward"`
	Commits       []api.LandedCommit `json:"commits"`
	BranchDeleted bool               `json:"branch_deleted"`
	Error         *Error             `json:"error"`
}

// PublicLand is the land that a token with the scope lands:read gets. Each field is one that everybody may see.
type PublicLand struct {
	// ID can be a text that the caller of the land chose.
	ID        string        `json:"id"`
	Repo      string        `json:"repo"`
	Ref       string        `json:"ref"`
	State     LandState     `json:"state"`
	CreatedAt string        `json:"created_at"`
	EndedAt   string        `json:"ended_at"`
	Checks    []PublicCheck `json:"checks"`
	// Tip, FastForward and Commits are set only when the land landed.
	Tip         string         `json:"tip"`
	FastForward bool           `json:"fast_forward"`
	Commits     []PublicCommit `json:"commits"`
	Error       *PublicError   `json:"error"`
}

type PublicCheck struct {
	Name      string      `json:"name"`
	State     CheckStatus `json:"state"`
	Until     string      `json:"until,omitempty"`
	RequestID string      `json:"request_id,omitempty"`
	Reused    bool        `json:"reused,omitempty"`
}

type PublicCommit struct {
	New string `json:"new"`
}

type PublicError struct {
	Code Code `json:"code"`
}

type PublicCheckRun struct {
	RequestID  string `json:"request_id"`
	Check      string `json:"check"`
	State      string `json:"state"`
	Status     string `json:"status"`
	AcceptedAt string `json:"accepted_at"`
	ClosedAt   string `json:"closed_at"`
	// OutputAvailable is true when the output route of the run has an answer.
	OutputAvailable bool `json:"output_available"`
}

type PublicLandList struct {
	Items  []PublicLand `json:"items"`
	Cursor string       `json:"cursor,omitempty"`
}

type PublicCheckRunList struct {
	Items []PublicCheckRun `json:"items"`
}
