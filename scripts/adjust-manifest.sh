#!/usr/bin/env nix
#! nix shell nixpkgs#yq-go -c bash
# shellcheck shell=bash

set -euo pipefail

manifest=$1

### SNP

yq eval -i '(.ReferenceValues | select(.snp != null) | .snp[] | select(.ProductName == "Genoa")) |= (
  .MinimumTCB.BootloaderVersion = 12 |
  .MinimumTCB.TEEVersion = 0 |
  .MinimumTCB.SNPVersion = 30 |
  .MinimumTCB.MicrocodeVersion = 91 |
  .MinimumMitigationVector = 1023 |
  .PlatformInfo = { "SMTEnabled":false, "ECCEnabled":true, "AliasCheckComplete":true } |
  .AllowedChipIDs = [
    "06B3977C15C8E92E9897EBC3A0BE1E6EF6E2E70F9B57A327854F8E735A608EC1E528821C2FA770E0DD175CFD421E492C45A164457C4C669674B695368C08D36D",
    "11495177E7796396BC5E4B8F239727AE12D8E8B0A7C2D3866D14ADC385D931DB6EC9AC27810CF8B8593E6C278C16DEA882036ABBF6820BC4EBF10E9A8F44FBF9",
    "1886AFB73CF8656295B87CC64457DF576C43F95F00B713B7F79F88239582CF423EFD9023E211AFEC216696078D30F39D13149699F184B4B30411F91FAF3F0D86",
    "5050718946CB028EAB9D7BB648468B4807F25229C3EE639B70F1D80251EF19CC18D3E47A991178A1A841112461D297E522F4E9C166EB20E612AB35F60E29FB1C"
  ]
)' "$manifest"

### TDX

if yq -e .ReferenceValues.tdx "$manifest" &>/dev/null; then
  yq eval -i '.ReferenceValues.tdx[].MinTCBEvaluationDataNumber=21' "$manifest"
  yq eval -i '.ReferenceValues.tdx[1]=.ReferenceValues.tdx[0]' "$manifest"
  yq eval -i '.ReferenceValues.tdx[0].MrSeam="ab62561a173acbd18ee50ff37750db44184c6cf5e886df74247cc575e163b04c34b9e18374757c235affa614d4127f6b"' "$manifest"
  yq eval -i '.ReferenceValues.tdx[0].AllowedPIIDs=["0c47f6f7587ddb0cfbb0fed9e4537ea7", "6454aa54f4f7490d2b946b6a3c20742c", "8aa932ac20e69d905aa0a5deb1666ab7"]' "$manifest"
  yq eval -i '.ReferenceValues.tdx[1].MrSeam="eddfa0c1750b39ba6c9b039c579a5039baea307f8290fc5e3636d70e6001749dc95a368b9d8a9c50c84d1c22b5642d3c"' "$manifest"
  yq eval -i '.ReferenceValues.tdx[1].AllowedPIIDs=["a524f8dfc71f20037064ff88d5a9528f"]' "$manifest"
fi

### Policies

# add required SAN for secret-service mesh cert.
yq eval -i '(.Policies[] | select(.WorkloadSecretID | contains("secret-service")).SANs) += [env(SECRET_SERVICE_K8S_INTERNAL_DOMAIN)]' "$manifest"
yq eval -i '(.Policies[] | select(.WorkloadSecretID | contains("secret-service")).SANs) += [strenv(SECRET_SERVICE_K8S_HEADLESS_DOMAIN)]' "$manifest"

# SAN[0] is used as the Common Name of the certificate
# The secret-service acts as our etcd root user, therefore requires root as the certs CN.
yq eval -i '(.Policies[] | select(.WorkloadSecretID | contains("secret-service")).SANs) |= ["root"] + .' "$manifest"

# Workloads and Unstructured API act as etcd clients, therefore require the name of a registered etcd user as the certs CN.
yq eval -i '(.Policies[] | select(.WorkloadSecretID | contains("workload-")).SANs) |= ["continuum-etcd-client"] + .' "$manifest"
yq eval -i '(.Policies[] | select(.WorkloadSecretID | contains("unstructured")).SANs) |= ["continuum-etcd-client"] + .' "$manifest"

# remove workload owner key because we don't use the functionality and it makes the trust story clearer
yq eval -i 'del(.WorkloadOwnerPubKeys)' "$manifest"
