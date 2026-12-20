package cirunner

// DefaultRunnerImage is the runner image a slot runs unless the policy pins
// another. It is the image the ARC scale sets pin by digest, so a job sees the
// same toolchain on a Citadel slot as on an ARC pod (D3).
const DefaultRunnerImage = "ghcr.io/actions/actions-runner@sha256:759a1d94a15b05941aba5196974ff43fe15b4cbba29b694b35cbc32a1166b232"

// SlotBudget is the cgroup budget of one slot container.
type SlotBudget struct {
	VCPU      int
	MemoryMB  int
	PidsLimit int
}

// poolBudgets mirrors the runner container limits of the ARC pool values, so a
// job that fits its ARC pool fits its Citadel slot. Pools not listed here get
// lightBudget: an unknown pool never gets more than the smallest budget.
var (
	lightBudget  = SlotBudget{VCPU: 2, MemoryMB: 6 * 1024, PidsLimit: 4096}
	mediumBudget = SlotBudget{VCPU: 2, MemoryMB: 8 * 1024, PidsLimit: 4096}
	buildBudget  = SlotBudget{VCPU: 3, MemoryMB: 20 * 1024, PidsLimit: 8192}

	poolBudgets = map[string]SlotBudget{
		"arc-runner-set":    lightBudget,
		"arc-runner-medium": mediumBudget,
		"arc-runner-build":  buildBudget,
		"arc-runner-large":  buildBudget,
	}
)

// BudgetFor returns the slot budget for a policy. One warm slot registers for
// every pool in the policy, so it takes the largest budget among them.
func BudgetFor(pools []string) SlotBudget {
	out := lightBudget
	for _, p := range pools {
		b, ok := poolBudgets[p]
		if !ok {
			continue
		}
		if b.MemoryMB > out.MemoryMB || (b.MemoryMB == out.MemoryMB && b.VCPU > out.VCPU) {
			out = b
		}
	}
	return out
}
