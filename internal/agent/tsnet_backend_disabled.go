//go:build !tsnet

package agent

const tsnetBuiltIn = false

func startTsnet(Config) (tailBackend, error) {
	return nil, ErrTsnetUnsupported
}
