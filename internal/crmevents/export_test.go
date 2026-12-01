package crmevents

import "gorm.io/gorm"

// SetBeforeCommit installs a hook that runs at the end of the claiming
// transaction, so a test can make the commit fail.
func SetBeforeCommit(r *Relay, f func(tx *gorm.DB) error) { r.beforeCommit = f }
