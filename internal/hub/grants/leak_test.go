package grants

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package's tests if any goroutine outlives them. The
// service asks approvers from a goroutine of its own, which is exactly the
// kind that outlives a request by mistake.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
