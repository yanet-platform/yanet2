package unrdup

type SavedBalance = balance

func PendingBalance() SavedBalance {
	return balance{rate: 1, capacity: 4000, last: ^uint64(0)}
}

func (m *backend) SetHistory(history map[[32]byte]SavedBalance) {
	m.history = history
}
