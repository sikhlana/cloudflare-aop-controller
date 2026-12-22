package cloudflare

import (
	"github.com/cloudflare/cloudflare-go/v7/origin_tls_client_auth"
	"github.com/cloudflare/cloudflare-go/v7/zones"
)

// The SDK's request fields are param.Field values from an internal package. Its root package builds them (F, Null),
// but importing it constructs every one of the SDK's services and adds about 20 MB to the binary, so these builders
// set the fields' exported Value, Null and Present in place, importing only the services the client calls.

func zoneListParams(page int) zones.ZoneListParams {
	var p zones.ZoneListParams

	p.Page.Value, p.Page.Present = float64(page), true
	p.PerPage.Value, p.PerPage.Present = perPage, true

	return p
}

func certificateListParams(zoneID string, page int) origin_tls_client_auth.HostnameCertificateListParams {
	var p origin_tls_client_auth.HostnameCertificateListParams

	p.ZoneID.Value, p.ZoneID.Present = zoneID, true
	p.Page.Value, p.Page.Present = int64(page), true
	p.PerPage.Value, p.PerPage.Present = perPage, true

	return p
}

func certificateNewParams(
	zoneID, certificatePEM, privateKeyPEM string,
) origin_tls_client_auth.HostnameCertificateNewParams {
	var p origin_tls_client_auth.HostnameCertificateNewParams

	p.ZoneID.Value, p.ZoneID.Present = zoneID, true
	p.Certificate.Value, p.Certificate.Present = certificatePEM, true
	p.PrivateKey.Value, p.PrivateKey.Present = privateKeyPEM, true

	return p
}

func certificateDeleteParams(zoneID string) origin_tls_client_auth.HostnameCertificateDeleteParams {
	var p origin_tls_client_auth.HostnameCertificateDeleteParams

	p.ZoneID.Value, p.ZoneID.Present = zoneID, true

	return p
}

func hostnameGetParams(zoneID string) origin_tls_client_auth.HostnameGetParams {
	var p origin_tls_client_auth.HostnameGetParams

	p.ZoneID.Value, p.ZoneID.Present = zoneID, true

	return p
}

// hostnameUpdateParams writes one hostname's link, enabled true or, to void it, null: never false.
func hostnameUpdateParams(zoneID string, w Write) origin_tls_client_auth.HostnameUpdateParams {
	var link origin_tls_client_auth.HostnameUpdateParamsConfig

	link.Hostname.Value, link.Hostname.Present = w.Hostname, true
	link.CERTID.Value, link.CERTID.Present = w.CertificateID, true
	link.Enabled.Present = true

	if w.Void {
		link.Enabled.Null = true
	} else {
		link.Enabled.Value = true
	}

	var p origin_tls_client_auth.HostnameUpdateParams

	p.ZoneID.Value, p.ZoneID.Present = zoneID, true
	p.Config.Value, p.Config.Present = []origin_tls_client_auth.HostnameUpdateParamsConfig{link}, true

	return p
}
