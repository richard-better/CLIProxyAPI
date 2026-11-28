# When go.sum changes, the build fails with the new vendorHash; paste it in below.
{
  lib,
  buildGoModule,
  self,
}:
let
  rev = self.shortRev or self.dirtyShortRev or "unknown";
in
buildGoModule {
  pname = "cli-proxy-api";
  version = "0-unstable-${builtins.substring 0 8 self.lastModifiedDate}";

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
      ../sdk
    ];
  };

  vendorHash = "sha256-WUbMD30d1CU1KWFey8dIG0K/lO4TCObiuDJowITRwk8=";

  subPackages = [ "cmd/server" ];
  ldflags = [
    "-s"
    "-w"
    "-X main.Version=${rev}"
    "-X main.Commit=${self.rev or self.dirtyRev or "unknown"}"
    "-X main.BuildDate=${self.lastModifiedDate}"
  ];

  postInstall = ''
    mv $out/bin/server $out/bin/cli-proxy-api
  '';

  meta = {
    description = "Proxy that serves CLI AI subscriptions as OpenAI, Gemini, Claude and Codex compatible APIs";
    homepage = "https://github.com/richard-better/CLIProxyAPI";
    license = lib.licenses.mit;
    mainProgram = "cli-proxy-api";
  };
}
