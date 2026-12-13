package node

import (
	"time"

	"github.com/GavinAstk/logitech-switcher/internal/lan"
)

func lanDial(addr, psk string) (*lan.Conn, error) {
	return lan.Dial(addr, []byte(psk), time.Second)
}

func lanGive(c *lan.Conn, target, prio int) error {
	return c.Write(&lan.Frame{Type: lan.TypeGive, Target: target, Prio: prio, Nonce: lan.NewNonce()})
}
