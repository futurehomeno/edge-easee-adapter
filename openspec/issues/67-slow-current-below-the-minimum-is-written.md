# 67 A configured slow current below the minimum is written as it is

Found while closing issue 53 (change `fewer-charging-writes`). `SetSlowChargingCurrentInAmperes`
(`src/internal/config/config.go`) takes any value, and `StartChargepointCharging` writes it for a start in mode `slow`
without the `min_charging_current` floor every other start now gets.

Reproduce: `cmd.config.set_float slow_charging_current_in_amperes 3`, then `cmd.charge.start` in mode `slow`: 3 A is
written as the dynamic current, below the 6 A minimum.

Would close it: the operator deciding whether the setter rejects a value below the minimum (as
`initial_charging_current` does), the start floors it, or a slow current below the minimum is a deliberate choice.
