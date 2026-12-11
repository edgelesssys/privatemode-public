# Pins from v0.34.0's CMakeLists.txt and cmake/external_projects/*.cmake.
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
    rev = "82ca617e5879d0efb0aba5b91b1c81852588af6f";
    fetchSubmodules = true;
    hash = "sha256-t7nv2O8f+1Ur+COG7yuimV0LG+9fMXkOy0Cj8CoL7Bs=";
  };
  flashmla = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "FlashMLA";
    rev = "847ef308bb7a6828c8117301f5a5a84a095a90e8";
    fetchSubmodules = true;
    hash = "sha256-xiTGfz7YHFHso580SyItn93ovHA1zIPj/jWGsI6z3C4=";
  };
  flashAttention = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "flash-attention";
    rev = "d8dca8f06c7458a0c0e79dd9400c0446a4e77b9c";
    fetchSubmodules = true;
    hash = "sha256-M0/N9sm9VF29/8eH2CE7AlLdNpisj8OULdBaHdBygB0=";
  };
  fmhaSm100 = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "MSA";
    rev = "51f4f5ce2d42783450579ed389d48b6028039192";
    fetchSubmodules = true;
    hash = "sha256-m0P0T+oLzWkt/XiW2vGH1JM9i+Eig9F+muf6BUcLR20=";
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
    rev = "9d9e928edc42475a67a523dd37814540d105f51c";
    fetchSubmodules = true;
    hash = "sha256-B6YvcOxZYPudEK/WjC9/MelNUjI1bjPwNJmanvDB6d4=";
  };
  tmlFa4 = pkgs.fetchFromGitHub {
    owner = "vllm-project";
    repo = "tml-fa4";
    rev = "75765e76a9c2c012c1f6ecd64577eb646eb4d303";
    fetchSubmodules = true;
    hash = "sha256-zw19GAgsA0+5XzJNGLInIMN4GMRXqJsLkiVViRkv6fI=";
  };
  # The CUDA branch uses v3.5.1; the other revision in upstream is ROCm-only.
  triton = pkgs.fetchFromGitHub {
    owner = "triton-lang";
    repo = "triton";
    tag = "v3.5.1";
    hash = "sha256-dyNRtS1qtU8C/iAf0Udt/1VgtKGSvng1+r2BtvT9RB4=";
  };
}
