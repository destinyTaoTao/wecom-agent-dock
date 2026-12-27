package config

// NativeMode applies only to group turns. It does not confer administrator
// status, change DM policy, or borrow the permission settings of a takeover.
type NativeMode string

const (
	Native     NativeMode = "native"
	NativeFull NativeMode = "native-full"
)

func (m NativeMode) Valid() bool { return m == Native || m == NativeFull }
