package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"golang.org/x/net/proxy"
)

type exporterConfig struct {
	bmcURL       string
	bmcUsername  string
	bmcPassword  string
	bmcHost      string
	otlpEndpoint string
	otlpUsername string
	otlpPassword string
	socks5Proxy  string
}

type bmcExporter struct {
	config     exporterConfig
	httpClient *http.Client
	bmcBaseURL *url.URL
	csrfToken  string
	gauges     struct {
		sensorReading      metric.Float64Gauge
		chassisPowerStatus metric.Float64Gauge
		chassisLedStatus   metric.Float64Gauge
		psuStatus          metric.Float64Gauge
		psuAcInputVoltage  metric.Float64Gauge
		psuAcInputPower    metric.Float64Gauge
		psuDcOutputCurrent metric.Float64Gauge
		psuDcOutputPower   metric.Float64Gauge
		psuTemperature1    metric.Float64Gauge
		psuTemperature2    metric.Float64Gauge
		psuFan1RPM         metric.Float64Gauge
		psuFan2RPM         metric.Float64Gauge
	}
}

var state = bmcExporter{}

func mustEnv(key string) string {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		panic(fmt.Sprintf("required environment variable %s is not set", key))
	}
	return v
}

func loadConfig() {
	state.config.bmcURL = mustEnv("BMC_URL")
	state.config.bmcUsername = mustEnv("BMC_USERNAME")
	state.config.bmcPassword = mustEnv("BMC_PASSWORD")
	state.config.otlpEndpoint = mustEnv("OTLP_ENDPOINT")
	state.config.otlpUsername = mustEnv("OTLP_USERNAME")
	state.config.otlpPassword = mustEnv("OTLP_PASSWORD")
	state.config.socks5Proxy = os.Getenv("SOCKS5_PROXY")
	state.config.bmcHost = os.Getenv("BMC_HOST")

	var err error
	state.bmcBaseURL, err = url.Parse(state.config.bmcURL)
	if err != nil {
		panic(fmt.Sprintf("invalid BMC_URL: %v", err))
	}

	if state.config.bmcHost == "" {
		state.config.bmcHost = state.bmcBaseURL.Hostname()
	}
}

func setupHTTPClient() {
	jar, err := cookiejar.New(nil)
	if err != nil {
		panic(fmt.Sprintf("cannot create cookie jar: %v", err))
	}

	tlsCfg := &tls.Config{InsecureSkipVerify: true} //nolint:gosec — BMC uses a self-signed cert

	transport := &http.Transport{TLSClientConfig: tlsCfg}

	if state.config.socks5Proxy != "" {
		proxyURL, err := url.Parse(state.config.socks5Proxy)
		if err != nil {
			panic(fmt.Sprintf("invalid SOCKS5_PROXY URL: %v", err))
		}
		dialer, err := proxy.FromURL(proxyURL, proxy.Direct)
		if err != nil {
			panic(fmt.Sprintf("cannot create SOCKS5 dialer: %v", err))
		}
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.Dial(network, addr)
		}
		log.Printf("SOCKS5 proxy configured: %s", state.config.socks5Proxy)
	}

	state.httpClient = &http.Client{
		Transport: transport,
		Jar:       jar,
	}
}

func login() {
	formData := url.Values{}
	formData.Set("username", state.config.bmcUsername)
	formData.Set("password", state.config.bmcPassword)

	req, err := http.NewRequest("POST", state.config.bmcURL+"/api/session", strings.NewReader(formData.Encode()))
	if err != nil {
		log.Printf("login: failed to build request: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("X-CSRFTOKEN", "null")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")

	resp, err := state.httpClient.Do(req)
	if err != nil {
		log.Printf("login: request failed: %v", err)
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 400 {
		log.Printf("login: HTTP %d body=%s", resp.StatusCode, string(body))
		return
	}

	var sessionResp struct {
		CSRFToken string `json:"CSRFToken"`
	}
	if err := json.Unmarshal(body, &sessionResp); err != nil || sessionResp.CSRFToken == "" {
		log.Printf("login: could not parse CSRFToken from response: %v body=%s", err, string(body))
		return
	}

	state.csrfToken = sessionResp.CSRFToken
	log.Printf("login: session established, host=%s", state.config.bmcHost)
}

func doRequest(path string) ([]byte, int) {
	req, err := http.NewRequest("GET", state.config.bmcURL+path, nil)
	if err != nil {
		log.Printf("failed to build request GET %s: %v", path, err)
		return nil, 0
	}
	req.Header.Set("X-CSRFTOKEN", state.csrfToken)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")

	resp, err := state.httpClient.Do(req)
	if err != nil {
		log.Printf("request failed GET %s: %v", path, err)
		return nil, 0
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, resp.StatusCode
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("failed to read response from GET %s: %v", path, err)
		return nil, resp.StatusCode
	}
	return body, resp.StatusCode
}

func bmcFetch(path string) []byte {
	body, status := doRequest(path)
	if status == 401 || status == 403 {
		log.Printf("authentication error (%d): GET %s — re-logging in", status, path)
		login()
		body, status = doRequest(path)
	}
	if status >= 400 {
		log.Printf("HTTP %s: GET %s", http.StatusText(status), path)
	}
	return body
}

func fetchSensors(ctx context.Context) {
	type Sensor struct {
		Name          string      `json:"name"`
		Type          string      `json:"type"`
		Reading       float64     `json:"reading"`
		SensorState   int         `json:"sensor_state"`
		Accessible    int         `json:"accessible"`
		Unit          string      `json:"unit"`
		LowerCrit     interface{} `json:"lower_critical_threshold"`
		LowerNonCrit  interface{} `json:"lower_non_critical_threshold"`
		HigherCrit    interface{} `json:"higher_critical_threshold"`
		HigherNonCrit interface{} `json:"higher_non_critical_threshold"`
	}

	body := bmcFetch("/api/sensors")
	if body == nil {
		return
	}

	var sensors []Sensor
	if err := json.Unmarshal(body, &sensors); err != nil {
		log.Printf("sensors: JSON decode error: %v", err)
		return
	}

	hostAttr := attribute.String("host", state.config.bmcHost)
	accessible, skipped := 0, 0

	for _, s := range sensors {
		if s.Accessible != 0 {
			skipped++
			continue
		}
		accessible++

		nameAttr := attribute.String("name", s.Name)
		typeAttr := attribute.String("type", s.Type)
		unitAttr := attribute.String("unit", s.Unit)

		state.gauges.sensorReading.Record(ctx, s.Reading,
			metric.WithAttributes(hostAttr, nameAttr, typeAttr, unitAttr))
	}

	log.Printf("sensors: %d accessible, %d skipped (inaccessible)", accessible, skipped)
}

func fetchChassisStatus(ctx context.Context) {
	type ChassisStatus struct {
		PowerStatus int `json:"power_status"`
		LedStatus   int `json:"led_status"`
	}

	body := bmcFetch("/api/chassis-status")
	if body == nil {
		return
	}

	var status ChassisStatus
	if err := json.Unmarshal(body, &status); err != nil {
		log.Printf("chassis-status: JSON decode error: %v", err)
		return
	}

	hostAttrs := metric.WithAttributes(attribute.String("host", state.config.bmcHost))
	state.gauges.chassisPowerStatus.Record(ctx, float64(status.PowerStatus), hostAttrs)
	state.gauges.chassisLedStatus.Record(ctx, float64(status.LedStatus), hostAttrs)
	log.Printf("chassis: power=%d led=%d", status.PowerStatus, status.LedStatus)
}

func fetchPowerSource(ctx context.Context) {
	type PSU struct {
		PowerSupplyStatus int     `json:"power_supply_status"`
		AcInputVoltage    float64 `json:"ac_input_voltage"`
		AcInputCurrent    float64 `json:"ac_input_current"`
		AcInputPower      int     `json:"ac_input_power"`
		DcOutputVoltage   float64 `json:"dc_12v_output_voltage"`
		DcOutputCurrent   float64 `json:"dc_12v_output_current"`
		DcOutputPower     int     `json:"dc_12v_output_power"`
		Temperature1      float64 `json:"temperature1"`
		Temperature2      float64 `json:"temperature2"`
		Fan1              int     `json:"fan1"`
		Fan2              int     `json:"fan2"`
		PSUID             string  `json:"psu_id"`
		PSUModel          string  `json:"psu_model"`
		PSUSerial         string  `json:"psu_serial_number"`
	}

	body := bmcFetch("/api/asrr/PowerSource")
	if body == nil {
		return
	}

	var psus []PSU
	if err := json.Unmarshal(body, &psus); err != nil {
		log.Printf("PowerSource: JSON decode error: %v", err)
		return
	}

	hostAttr := attribute.String("host", state.config.bmcHost)

	for i, psu := range psus {
		idxStr := fmt.Sprintf("%d", i)
		idxAttr := attribute.String("psu_index", idxStr)
		baseAttrs := metric.WithAttributes(hostAttr, idxAttr)
		state.gauges.psuStatus.Record(ctx, float64(psu.PowerSupplyStatus), baseAttrs)
		state.gauges.psuAcInputVoltage.Record(ctx, psu.AcInputVoltage, baseAttrs)
		state.gauges.psuAcInputPower.Record(ctx, float64(psu.AcInputPower), baseAttrs)
		state.gauges.psuDcOutputCurrent.Record(ctx, psu.DcOutputCurrent, baseAttrs)
		state.gauges.psuDcOutputPower.Record(ctx, float64(psu.DcOutputPower), baseAttrs)
		state.gauges.psuTemperature1.Record(ctx, psu.Temperature1, baseAttrs)
		state.gauges.psuTemperature2.Record(ctx, psu.Temperature2, baseAttrs)
		state.gauges.psuFan1RPM.Record(ctx, float64(psu.Fan1), baseAttrs)
		state.gauges.psuFan2RPM.Record(ctx, float64(psu.Fan2), baseAttrs)

		log.Printf("PSU[%d] %s %s: status=%d ac=%.1fV/%.2fA/%dW dc=%.2fV/%.2fA/%dW t1=%.0f°C t2=%.0f°C fan1=%d RPM",
			i, strings.TrimSpace(psu.PSUID), strings.TrimSpace(psu.PSUModel),
			psu.PowerSupplyStatus,
			psu.AcInputVoltage, psu.AcInputCurrent, psu.AcInputPower,
			psu.DcOutputVoltage, psu.DcOutputCurrent, psu.DcOutputPower,
			psu.Temperature1, psu.Temperature2, psu.Fan1)
	}
}

func main() {
	loadConfig()
	setupHTTPClient()
	login()

	ctx := context.Background()

	otlpAuth := base64.StdEncoding.EncodeToString([]byte(
		state.config.otlpUsername + ":" + state.config.otlpPassword))

	exporter, err := otlpmetrichttp.New(ctx,
		otlpmetrichttp.WithEndpointURL(state.config.otlpEndpoint),
		otlpmetrichttp.WithHeaders(map[string]string{
			"Authorization": "Basic " + otlpAuth,
		}),
	)
	if err != nil {
		panic(fmt.Sprintf("cannot create OTLP exporter: %s", err))
	}

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer provider.Shutdown(ctx)

	meter := provider.Meter("am5d4id-exporter")

	mustGauge := func(name string) metric.Float64Gauge {
		g, err := meter.Float64Gauge(name)
		if err != nil {
			panic(fmt.Sprintf("cannot create gauge %s: %v", name, err))
		}
		return g
	}

	state.gauges.sensorReading = mustGauge("am5d4id_sensor_reading")
	state.gauges.chassisPowerStatus = mustGauge("am5d4id_chassis_power_status")
	state.gauges.chassisLedStatus = mustGauge("am5d4id_chassis_led_status")
	state.gauges.psuStatus = mustGauge("am5d4id_psu_status")
	state.gauges.psuAcInputVoltage = mustGauge("am5d4id_psu_ac_input_voltage_volts")
	state.gauges.psuAcInputPower = mustGauge("am5d4id_psu_ac_input_power_watts")
	state.gauges.psuDcOutputCurrent = mustGauge("am5d4id_psu_dc_output_current_amperes")
	state.gauges.psuDcOutputPower = mustGauge("am5d4id_psu_dc_output_power_watts")
	state.gauges.psuTemperature1 = mustGauge("am5d4id_psu_temperature1_celsius")
	state.gauges.psuTemperature2 = mustGauge("am5d4id_psu_temperature2_celsius")
	state.gauges.psuFan1RPM = mustGauge("am5d4id_psu_fan1_rpm")
	state.gauges.psuFan2RPM = mustGauge("am5d4id_psu_fan2_rpm")

	for {
		log.Printf("fetching BMC metrics for host=%s", state.config.bmcHost)
		fetchSensors(ctx)
		fetchChassisStatus(ctx)
		fetchPowerSource(ctx)

		var rm metricdata.ResourceMetrics
		if err := reader.Collect(ctx, &rm); err != nil {
			log.Printf("metrics collect error: %v", err)
		} else {
			points := 0
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if g, ok := m.Data.(metricdata.Gauge[float64]); ok {
						points += len(g.DataPoints)
					}
				}
			}
			log.Printf("collected %d data points across %d scope(s)", points, len(rm.ScopeMetrics))
			if err := exporter.Export(ctx, &rm); err != nil {
				if strings.Contains(err.Error(), "401") {
					log.Printf("OTLP authentication failed (check OTLP_USERNAME and OTLP_PASSWORD): %v", err)
				} else {
					log.Printf("OTLP push error: %v", err)
				}
			} else {
				log.Printf("metrics pushed successfully to %s", state.config.otlpEndpoint)
			}
		}

		time.Sleep(60 * time.Second)
	}
}
