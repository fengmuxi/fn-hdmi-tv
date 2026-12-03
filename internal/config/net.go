package config

import (
	"fmt"
	"net"
)

// dialUDP 建立一条不发送数据的 UDP 连接，用于探测本机出口地址。
func dialUDP() (net.Conn, error) {
	return net.Dial("udp", "223.5.5.5:53")
}

// LocalIP 返回本机在局域网中的 IPv4 地址；拿不到时返回错误。
func LocalIP() (string, error) {
	conn, err := dialUDP()
	if err != nil {
		return "", err
	}
	defer conn.Close()

	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr.IP == nil {
		return "", fmt.Errorf("无法解析本地地址")
	}
	ip := addr.IP.To4()
	if ip == nil {
		return "", fmt.Errorf("本机没有 IPv4 地址")
	}
	return ip.String(), nil
}
