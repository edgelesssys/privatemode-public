# Pins from v0.32.0's CMakeLists.txt and cmake/external_projects/*.cmake.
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
    rev = "1e1842a833699298f7afc02eefb2ed168fff6938";
    fetchSubmodules = true;
    hash = "sha256-IZDD9si9G+0/7CxwYgK7ldBm8qOaPWxvRXXLXmFPU7k=";
  };
  flashmla = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "FlashMLA";
    rev = "0eee43b12f034b657133cf2afca6a72ebb6efccf";
    fetchSubmodules = true;
    hash = "sha256-KTKS0esbYueUYIc3Is5QD5s8h5U9wkYHETGMAvNTt2A=";
  };
  flashAttention = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "flash-attention";
    rev = "9cd61de38763d712bb6ce56e2a02cc2bf718c89f";
    fetchSubmodules = true;
    hash = "sha256-kxcNYTwh7/VNgP1yLTuuhJPIY48awcTgekOqAiIolLE=";
  };
  fmhaSm100 = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "MSA";
    rev = "968061ab16cb14991a5c7d4c0e8eabf531be0dcf";
    fetchSubmodules = true;
    hash = "sha256-KDDjfMXys47XeYTMS3eQC+qa257XU88PikoEsMaCO9g=";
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
    rev = "17a037d98da546deb4591e967cf961a43c034d8b";
    fetchSubmodules = true;
    hash = "sha256-1IYJcMN70jY9gT/OWNhyEZswc1h1+b+HsSbZ8uLPQSQ=";
  };
  tmlFa4 = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "tml-fa4";
    rev = "75765e76a9c2c012c1f6ecd64577eb646eb4d303";
    fetchSubmodules = true;
    hash = "sha256-zw19GAgsA0+5XzJNGLInIMN4GMRXqJsLkiVViRkv6fI=";
  };
  qutlass = pkgs.fetchFromGitHub {
    owner = "IST-DASLab";
    repo = "qutlass";
    rev = "e74319e3405ce6d71965732880f5dc1f52371f64";
    fetchSubmodules = true;
    hash = "sha256-CqxFiaa6I6clqCXTGJkC1l2dyrt+NfAj+M0B4DrRwMQ=";
  };
  # The CUDA branch uses v3.5.1; the other revision in upstream is ROCm-only.
  triton = pkgs.fetchFromGitHub {
    owner = "triton-lang";
    repo = "triton";
    tag = "v3.5.1";
    hash = "sha256-dyNRtS1qtU8C/iAf0Udt/1VgtKGSvng1+r2BtvT9RB4=";
  };
}
