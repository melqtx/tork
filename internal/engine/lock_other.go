//go:build !unix

package engine

type engineLock struct{}

func acquireEngineLock(string) (*engineLock, error) {
	return &engineLock{}, nil
}

func (l *engineLock) Close() {}
