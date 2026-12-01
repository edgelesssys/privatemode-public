package attestation

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseReport(t *testing.T) {
	// https://docs.nvidia.com/attestation/specs/latest/opaque-data-format.html
	const versioned = "4e5644414f44000002000000" +
		"030086000a003632302e37302e303600060086000800008610970d0000000c00820008000100000007000000"

	for _, tc := range []struct {
		name   string
		opaque string
	}{
		{"versioned", versioned},
		{"new minor and patch", "4e5644414f44000002050900" + versioned[24:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opaque, err := hex.DecodeString(tc.opaque)
			require.NoError(t, err)
			data, settings := signedReport(t, opaque)
			report, err := ParseReport(data)
			require.NoError(t, err)
			require.Equal(t, "620.70.06", report.DriverVersion())
			vbios, err := report.VBIOSVersion()
			require.NoError(t, err)
			require.Equal(t, "97.10.86.00.0d", vbios)
			require.Equal(t, []uint32{1, 7}, report.SPDMResponse.OpaqueData.MeasurementCount)
			require.Equal(t, []byte{0xab, 0xcd}, report.SPDMResponse.MeasurementRecords[0].Measurement.Value)
			require.NoError(t, report.Verify(settings))
			wrongNonce := settings
			wrongNonce.Nonce[0] ^= 1
			require.ErrorContains(t, report.Verify(wrongNonce), "nonce mismatch")
			wrongDriver := settings
			wrongDriver.AllowedDriverVersions = []string{"610.57.04"}
			require.ErrorContains(t, report.Verify(wrongDriver), "driver version mismatch")

			// The signature covers the original bytes, including the opaque header.
			data[97] ^= 1 // Opaque header minor version.
			tampered, err := ParseReport(data)
			require.NoError(t, err)
			require.ErrorContains(t, tampered.Verify(settings), "signature verification failed")

			for length := range data {
				_, err := ParseReport(data[:length])
				require.Error(t, err, "truncated report length %d", length)
			}
		})
	}
}

func TestParseReportRejectsMalformedData(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opaque string
	}{
		{"truncated version header", "4e5644414f44000002"},
		{"unsupported profile", "4e5644414f44010002000000"},
		{"unsupported header major", "4e5644414f44000003000000"},
		{"legacy format", "03000a003632302e37302e30360006000800008610970d000000"},
		{"invalid magic", "005644414f44000002000000"},
		{"truncated versioned entry header", "4e5644414f440000020000000300860001"},
		{"truncated versioned value", "4e5644414f4400000200000003008600ffff00"},
		{"invalid measurement counts", "4e5644414f440000020000000c0082000300010203"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opaque, err := hex.DecodeString(tc.opaque)
			require.NoError(t, err)
			data, _ := signedReport(t, opaque)
			_, err = ParseReport(data)
			require.Error(t, err)
		})
	}
	for _, tc := range []struct {
		name   string
		offset int
		value  byte
		want   string
	}{
		{"oversized measurement record", 42, 255, "report too short for measurement records"},
		{"short DMTF header", 47, 2, "DMTF measurement header too short"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opaque, err := hex.DecodeString("4e5644414f44000002000000")
			require.NoError(t, err)
			data, _ := signedReport(t, opaque)
			data[tc.offset] = tc.value
			_, err = ParseReport(data)
			require.ErrorContains(t, err, tc.want)
		})
	}
	t.Run("short VBIOS", func(t *testing.T) {
		opaque, err := hex.DecodeString("4e5644414f4400000200000006008600010000")
		require.NoError(t, err)
		data, _ := signedReport(t, opaque)
		report, err := ParseReport(data)
		require.NoError(t, err)
		_, err = report.VBIOSVersion()
		require.Error(t, err)
	})
}

func signedReport(t *testing.T, opaque []byte) ([]byte, VerificationSettings) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	nonce := [32]byte{1, 2, 3, 4}
	data := append([]byte{0x11, 0xe0, 1, 0xff}, nonce[:]...)
	data = append(data, 0) // Slot ID ends the 37-byte GET_MEASUREMENTS request.
	data = append(data, 0x11, 0x60, 0, 0, 1, 9, 0, 0)
	data = append(data, 1, 1, 5, 0, 1, 2, 0, 0xab, 0xcd)
	data = append(data, make([]byte, 32)...)
	data = binary.LittleEndian.AppendUint16(data, uint16(len(opaque)))
	data = append(data, opaque...)
	digest := sha512.Sum384(data)
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	require.NoError(t, err)
	data = append(data, r.FillBytes(make([]byte, 48))...)
	data = append(data, s.FillBytes(make([]byte, 48))...)
	return data, VerificationSettings{
		Nonce: nonce, CertChain: []*x509.Certificate{{PublicKey: &key.PublicKey}},
		AllowedDriverVersions: []string{"620.70.06"},
		AllowedVBIOSVersions:  []string{"97.10.86.00.0d"},
	}
}
