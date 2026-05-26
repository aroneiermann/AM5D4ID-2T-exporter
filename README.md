# am5d4id-exporter

Polls an ASRockRack AM5D4ID BMC every 60 seconds and pushes metrics to an OTLP HTTP endpoint.

## Metrics

| Metric | Description |
|--------|-------------|
| `am5d4id_sensor_reading` | IPMI sensor values (temp, voltage, fan, etc.) |
| `am5d4id_sensor_state` | Sensor health state |
| `am5d4id_sensor_threshold_*` | Lower/upper critical and non-critical thresholds |
| `am5d4id_chassis_power_status` | Chassis power state |
| `am5d4id_chassis_led_status` | Chassis LED state |
| `am5d4id_psu_*` | PSU status, AC/DC voltages, currents, power, temps, fan RPMs |

## Configuration

All config is via environment variables:

| Variable | Required | Description |
|----------|----------|-------------|
| `BMC_URL` | yes | Base URL of the BMC, e.g. `https://192.168.1.1` |
| `BMC_USERNAME` | yes | BMC login username |
| `BMC_PASSWORD` | yes | BMC login password |
| `BMC_HOST` | no | Label for the `host` attribute (defaults to hostname from `BMC_URL`) |
| `OTLP_ENDPOINT` | yes | OTLP HTTP endpoint, e.g. `https://collector/v1/metrics` |
| `OTLP_USERNAME` | yes | HTTP Basic Auth username for OTLP |
| `OTLP_PASSWORD` | yes | HTTP Basic Auth password for OTLP |
| `SOCKS5_PROXY` | no | SOCKS5 proxy URL, e.g. `socks5://127.0.0.1:1234` |

## Run

```sh
go run am5d4id-exporter.go
```
