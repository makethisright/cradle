// Package wireguard is the service type of cradle-wg, an exit that creates a
// WireGuard interface from a wg-quick configuration file.
package wireguard

import (
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/render"
)

const ifname = "wg0"

var Type = conf.ServiceType{
	Name:  "wireguard",
	About: "a WireGuard exit configured from a wg-quick file",
	Exit:  ifname,
	Settings: []conf.TypeSetting{
		{
			Key:       "ConfigFile",
			Usage:     "the wg-quick configuration",
			Required:  true,
			File:      true,
			Multiline: true,
			CheckFile: checkConfig,
		},
	},
	Process: process,
}

func checkConfig(data []byte) error {
	_, err := render.ParseWGQuick(string(data))
	return err
}

func process(s map[string]string) (conf.Process, error) {
	return conf.Process{
		Program:  "cradle-wg",
		Args:     []string{"up", ifname},
		Stop:     []string{"down", ifname},
		Files:    map[string]string{"config": s["ConfigFile"]},
		NetAdmin: true,
	}, nil
}
