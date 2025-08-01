//go:build !windows

package agent

import (
	"github.com/shirou/gopsutil/v4/sensors"
)

var getTempFn = sensors.TemperaturesWithContext
