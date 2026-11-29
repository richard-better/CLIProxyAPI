# The quota-share plugin (contrib/quota-share), built as a shared library. The output is a
# plugin directory: point `plugins.dir` at it. When contrib/quota-share/go.sum changes, the
# build fails with the new vendorHash; paste it in below.
{
  lib,
  stdenv,
  buildGoModule,
}:
let
  extension = if stdenv.hostPlatform.isDarwin then "dylib" else "so";
in
buildGoModule {
  pname = "cli-proxy-api-quota-share";
  version = "0.1.0";

  src = ../contrib/quota-share;

  vendorHash = "sha256-g+yaVIx4jxpAQ/+WrGKxhVeliYx7nLQe/zsGpxV4Fn4=";

  env.CGO_ENABLED = 1;

  buildPhase = ''
    runHook preBuild
    go build -buildmode=c-shared -trimpath -ldflags "-s -w" -o quota-share.${extension} .
    runHook postBuild
  '';

  checkPhase = ''
    runHook preCheck
    go test ./...
    runHook postCheck
  '';

  installPhase = ''
    runHook preInstall
    install -Dm644 quota-share.${extension} $out/quota-share.${extension}
    runHook postInstall
  '';

  meta = {
    description = "CLIProxyAPI plugin that caps each client key's share of subscription windows";
    homepage = "https://github.com/richard-better/CLIProxyAPI";
    license = lib.licenses.mit;
  };
}
