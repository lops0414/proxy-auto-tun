//go:build !windows

package netstack

import "errors"

func ListeningPorts() ([]uint16, error) {
	return nil, errors.New("netstack: 当前平台不支持监听端口枚举")
}
