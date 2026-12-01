package debrid

// setRecoveryFaults makes the recovery's database reads and the record's restore fail, as a
// database error would (nil leaves one alone); restore removes them.
func setRecoveryFaults(restoreErr, linkErr, recordedErr func() error) (restore func()) {
	restoreFault, ourLinkFault, recordedFault = restoreErr, linkErr, recordedErr
	return func() { restoreFault, ourLinkFault, recordedFault = nil, nil, nil }
}
