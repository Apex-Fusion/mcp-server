{ pkgs ? import <nixpkgs> {} }:

pkgs.mkShell {
  buildInputs = with pkgs; [
    go        # builder and signer
    nodejs_22 # npm package of the signer
    python3   # tests of the release script
    jq        # hosted/internal/deployment/gen-scripts.sh
  ];
}
