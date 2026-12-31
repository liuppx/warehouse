package user

import (
	"context"
	"errors"
)

const (
	AccountActive          = "active"
	AccountDisabled        = "disabled"
	AccountPendingDeletion = "pending_deletion"
)

func (u *User) Enabled() bool {
	return u != nil && (u.AccountStatus == "" || u.AccountStatus == AccountActive)
}

type ActivityKind uint8

const (
	BusinessActivity ActivityKind = iota
	LoginActivity
	StorageWrite
)

type ActivityRecorder interface {
	RecordActivity(context.Context, string, ActivityKind) error
}

var ErrProtectedAccount = errors.New("protected account")
var ErrStatusConflict = errors.New("account status changed")

type StatusManager interface {
	SetAccountStatus(ctx context.Context, id, expected, next string, protectedWallets []string) error
}

func ValidStatusChange(from, to string) bool {
	switch from {
	case AccountActive:
		return to == AccountDisabled
	case AccountDisabled:
		return to == AccountActive || to == AccountPendingDeletion
	case AccountPendingDeletion:
		return to == AccountActive || to == AccountDisabled
	}
	return false
}
