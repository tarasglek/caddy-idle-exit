#!/bin/bash
# End to end: socket-activated Caddy (user systemd) on fd/3 http, fd/4 h1+h2, fdgram/5 h3, idle_exit 1s.
# Needs: go, curl with HTTP/3, systemd --user. Ports 28080/28443 on 127.0.0.1.
set -u; cd "$(dirname "$0")"; T=$(mktemp -d); U=idle-exit-e2e-$$
clean() { systemctl --user stop $U.socket $U.service 2>/dev/null; systemctl --user reset-failed $U.socket $U.service 2>/dev/null; }
clean; trap 'clean; rm -rf $T' EXIT
go build -o $T/caddy ./caddy || exit 1
head -c 8000000 /dev/urandom > $T/big.bin; echo small > $T/small.txt
cat > $T/Caddyfile <<EOC
{
	admin off
	persist_config off
	skip_install_trust
	storage file_system $T/data
	on_demand_tls {
		ask http://127.0.0.1:28081/ask
	}
	servers fd/3 {
		listener_wrappers {
			idle_exit 1s
		}
	}
	servers fd/4 {
		listener_wrappers {
			idle_exit 1s
			tls
		}
		packet_conn_wrappers {
			idle_exit
		}
	}
}
http://127.0.0.1:28081 {
	bind 127.0.0.1
	respond /ask 200
}
http:// {
	bind fd/3
	respond "plain ok"
}
https:// {
	bind fd/4 {
		protocols h1 h2
	}
	bind fdgram/5 {
		protocols h3
	}
	tls internal {
		on_demand
	}
	root * $T
	file_server
}
EOC
systemd-run --user -q --unit=$U -p StartLimitIntervalSec=0 \
  --socket-property=ListenStream=127.0.0.1:28080 --socket-property=ListenStream=127.0.0.1:28443 \
  --socket-property=ListenDatagram=127.0.0.1:28443 $T/caddy run --config $T/Caddyfile --adapter caddyfile || exit 1

R="--resolve a.test:28443:127.0.0.1 -k -s -m 20"
ok=0; bad=0
chk() { if [ "$2" = "$3" ]; then ok=$((ok+1)); echo "ok   $1"; else bad=$((bad+1)); echo "FAIL $1: got '$2' want '$3'"; fi; }
pid() { systemctl --user show -p MainPID --value $U.service; }
# Wait for the running Caddy to exit; tail --pid is notified by the kernel, no polling loop here.
gone() { p=$(pid); [ "$p" = 0 ] && echo exited && return; timeout 5 tail --pid=$p -f /dev/null && echo exited || echo "still running"; }

# Intent: the first packet on each socket type starts Caddy and is answered.
chk "cold http on fd/3"   "$(curl $R http://127.0.0.1:28080/ -w ' %{http_code}')" "plain ok 200"; gone >/dev/null
chk "cold h2 on fd/4"     "$(curl $R --http2 https://a.test:28443/small.txt -o /dev/null -w '%{http_version} %{http_code}')" "2 200"; gone >/dev/null
chk "cold h3 on fdgram/5" "$(curl $R --http3-only https://a.test:28443/small.txt -o /dev/null -w '%{http_version} %{http_code}')" "3 200"
# Intent: Caddy exits after the idle timeout and systemd keeps all three sockets.
chk "exits when idle" "$(gone)" "exited"
chk "sockets kept" "$(ss -Hlntu src 127.0.0.1 | rg -c ':2808[0]|:28443')" "3"
# Intent: a transfer longer than the timeout is not cut (TCP: open conn; UDP: packet activity).
for p in --http2 --http3-only; do
	chk "8 MB at 2 MB/s over $p" "$(curl $R $p --limit-rate 2M https://a.test:28443/big.bin -o $T/out -w '%{http_code}') $(cmp -s $T/big.bin $T/out && echo same)" "200 same"
	gone >/dev/null
done
# Intent: repeated wake/exit cycles never trip systemd's start limit.
f=0; for i in $(seq 10); do c=$(curl $R --http2 https://a.test:28443/small.txt -o /dev/null -w '%{http_code}'); [ "$c" = 200 ] || f=$((f+1)); gone >/dev/null; done
chk "10 wake/exit cycles" "$f" "0"
# Intent: every idle exit was clean (exit 0). Stop first, so the journal holds the whole run.
clean; chk "no crash or failed exit" "$(journalctl --user -q -u $U.service -o cat | rg -c 'panic|Failed with result|status=[1-9]' || true)" ""
echo "== $ok ok, $bad fail"; [ $bad = 0 ]
