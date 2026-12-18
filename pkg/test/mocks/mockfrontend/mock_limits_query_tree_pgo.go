package mockfrontend

// QueryTreePGOEnabled mocks the temporary PGO rollout gate.
func (m *MockLimits) QueryTreePGOEnabled(tenant string) bool {
	ret := m.Called(tenant)
	if fn, ok := ret.Get(0).(func(string) bool); ok {
		return fn(tenant)
	}
	return ret.Bool(0)
}
