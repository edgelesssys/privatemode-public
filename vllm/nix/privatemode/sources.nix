# Pins from v0.35.0's CMakeLists.txt and cmake/external_projects/*.cmake.
# Each kernel project depends on its own submodule APIs and CUTLASS revision.
{ pkgs }:
{
  cutlass = pkgs.fetchFromGitHub {
    owner = "NVIDIA";
    repo = "cutlass";
    tag = "v4.7.1";
    hash = "sha256-z/jASQGRj9fYwgyJKvzWgowG7j2zNKb3xeFUzYwwLQA=";
  };
  deepgemm = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "DeepGEMM";
    rev = "44cba7d28066182852005c59052f035ebc18e211";
    fetchSubmodules = true;
    hash = "sha256-vqxMwJbqNO8SZ3kKVziA/bWPZuAmAORrVY+Rgs5IF/4=";
  };
  flashmla = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "FlashMLA";
    rev = "b18ed7442d7da2fdc38eac11436e28acc04cb1e6";
    fetchSubmodules = true;
    hash = "sha256-vGzXpOLmI1bgqQ9XZVBy7yleV/Jik9UAgPVlBihytp0=";
  };
  flashAttention = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "flash-attention";
    rev = "1b32c5caf71f5183248bdeda0855d4669b1d8744";
    fetchSubmodules = true;
    hash = "sha256-i0aRPYQcmDewdA3RMhI0nzqkQG3FfxwWNwu32fiR4Ks=";
  };
  fmhaSm100 = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "MSA";
    rev = "14437868b453b3efc858878e24754cb5523e7d69";
    fetchSubmodules = true;
    hash = "sha256-rXbj3qUktP2HJxxWJ7Ujw871cfMFwrgyPdEsXk3akwg=";
  };
  deepselect = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "DeepSelect";
    rev = "d96d33afe1fab0d6066da49cdc91e64c2bee65ea";
    fetchSubmodules = true;
    hash = "sha256-4515RDdI1fYfeK5igyR970FjlgusbHDYxTcpcqPwQoI=";
  };
  flashkda = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "FlashKDA";
    rev = "a32181e2efebb75d500912a53a98b8b2a6866e03";
    fetchSubmodules = true;
    hash = "sha256-08PMdM2yWMrW77wnIlfM+prWI/U87S1dv/WtubR2RKc=";
  };
  tmlFa4 = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "tml-fa4";
    rev = "2133206ae50288d266dd2b82edfc7cf0cca01006";
    fetchSubmodules = true;
    hash = "sha256-zoz+m9/UEh/38U5jfN5dqk+BiEQrRQy0XiNUdoQJxDc=";
  };
  # The CUDA branch uses v3.5.1; the other revision in upstream is ROCm-only.
  triton = pkgs.fetchFromGitHub {
    owner = "triton-lang";
    repo = "triton";
    tag = "v3.5.1";
    hash = "sha256-dyNRtS1qtU8C/iAf0Udt/1VgtKGSvng1+r2BtvT9RB4=";
  };
}
