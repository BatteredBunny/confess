{
  self,
  testers,
  python3,
  writeText,
}:
let
  python = python3.withPackages (ps: [ ps.websockets ]);
  exerciseService = writeText "exercise-confess.py" ''
    import json
    import sys
    from urllib.request import Request, urlopen

    from websockets.sync.client import connect

    port, phase = sys.argv[1:]
    base_url = f"http://127.0.0.1:{port}"
    message = "confession survives service restart"
    background = "fox.png"
    emoji = "\N{CAT}"

    def post(path, payload):
        request = Request(
            base_url + path,
            data=json.dumps(payload).encode(),
            headers={"Content-Type": "application/json"},
        )
        with urlopen(request, timeout=5) as response:
            assert response.status == 200, response.status
            return response.read()

    with connect(f"ws://127.0.0.1:{port}/ws", open_timeout=5, close_timeout=5) as ws:
        snapshot = json.loads(ws.recv(timeout=5))
        assert snapshot["type"] == 0, snapshot

        if phase == "create":
            post("/api/confess", {
                "confession": message,
                "public": True,
                "background": background,
            })
            event = json.loads(ws.recv(timeout=5))
            assert event["type"] == 1 and event["confession"] == message, event
            confession_id = event["id"]
            reply = post(f"/api/react/{confession_id}", {"emoji": emoji})
            assert json.loads(reply)["reactions"] == {emoji: 1}, reply
            update = json.loads(ws.recv(timeout=5))
            assert update == {
                "type": 2, "confessionId": confession_id, "reactions": {emoji: 1},
            }, update
        else:
            assert phase == "verify", phase
            matches = [row for row in snapshot["confessions"] or [] if row["confession"] == message]
            assert len(matches) == 1, snapshot
            assert matches[0]["background"] == background, matches
            assert matches[0]["reactions"] == {emoji: 1}, matches
  '';
in
testers.nixosTest {
  name = "confess";

  interactive.nodes.machine = {
    virtualisation.forwardPorts = [
      {
        from = "host";
        host.port = 8888;
        guest.port = 8888;
      }
    ];
  };

  nodes.machine =
    { ... }:
    {
      imports = [
        self.nixosModules.default
      ];

      nixpkgs.overlays = [
        self.overlays.default
      ];

      environment.systemPackages = [ python ];
      environment.etc."exercise-confess.py".source = exerciseService;

      services.confess-web = {
        enable = true;
        port = 8888;
        dataDir = "/srv/confess-test";
      };
    };

  testScript =
    { nodes, ... }:
    let
      port = toString nodes.machine.services.confess-web.port;
    in
    ''
      start_all()
      machine.wait_for_unit("confess-web.service")
      machine.wait_for_open_port(${port})
      machine.succeed("curl -fsS http://127.0.0.1:${port}/ | grep -q /static/js/script.js")
      machine.succeed("curl -fsS http://127.0.0.1:${port}/static/js/script.js | grep -q 'new WebSocket'")
      machine.succeed("python3 /etc/exercise-confess.py ${port} create")
      machine.succeed("test -s /srv/confess-test/confess.db")

      machine.succeed("systemctl restart confess-web.service")
      machine.wait_for_unit("confess-web.service")
      machine.wait_for_open_port(${port})
      machine.succeed("python3 /etc/exercise-confess.py ${port} verify")
    '';
}
