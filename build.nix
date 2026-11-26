{ buildGoLatestModule }:
buildGoLatestModule {
  src = ./.;

  name = "confess";
  vendorHash = "sha256-Vq0+S9xpPXasWpGI/f1+/CcrRJFR68BCocYTmQi8G9M=";

  ldflags = [
    "-s"
    "-w"
  ];

  preInstall = ''
    mkdir $out
    cp -r static $out/static
  '';

  meta = {
    description = "Confessional website backend";
    homepage = "https://github.com/BatteredBunny/confess";
    mainProgram = "confess";
  };
}
