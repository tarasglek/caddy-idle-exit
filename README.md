# caddy-idle-exit

Caddy exits when idle. systemd holds the sockets and starts Caddy again on the next packet.

Idle means no open TCP connection and no UDP (HTTP/3) packet for the whole timeout.

## Build

    xcaddy build --with github.com/tarasglek/caddy-idle-exit

## Use

systemd socket, fds in this order (Caddy binds them by number):

    # caddy.socket
    [Socket]
    ListenStream=80
    ListenStream=443
    ListenDatagram=443

    # caddy.service
    [Unit]
    StartLimitIntervalSec=0
    [Service]
    ExecStart=/usr/bin/caddy run --config /etc/caddy/Caddyfile
    Restart=on-failure

Enable the socket, not the service. Caddyfile:

    {
        servers fd/3 {
            listener_wrappers {
                idle_exit 15m
            }
        }
        servers fd/4 {
            listener_wrappers {
                idle_exit 15m
                tls
            }
            packet_conn_wrappers {
                idle_exit
            }
        }
    }
    http:// {
        bind fd/3
    }
    https:// {
        bind fd/4 {
            protocols h1 h2
        }
        bind fdgram/5 {
            protocols h3
        }
    }

Put `idle_exit` only on public servers. On an internal server (for example an
on-demand TLS `ask` endpoint) Caddy's own keep-alive connection holds it up forever.

## How

- TCP: a listener wrapper counts open connections.
- UDP: a packet conn wrapper notes the time of each read batch. It keeps the
  real `*net.UDPConn` underneath, so quic-go keeps batched reads, GSO and ECN.
  Any other conn type panics at start: a silent fallback would cut HTTP/3 transfers.
- Exit: close own listeners (queued connections stay in systemd's socket for the
  next start), `caddy.Stop`, wait up to 2 s for connections accepted just before, exit 0.

## Limits

- A request that arrives in the instant of exit can still fail: Go's net/http
  drops an HTTP/1.1 request read after shutdown began.
- Managed (not on-demand) certificates: the first TLS client after a start can
  race the certificate load and fail. On-demand TLS does not have this problem.
- An idle but open HTTP/3 connection does not keep Caddy up; the client reconnects.
- One idle timeout per process; the last one configured wins.

## Test

    go test -race .
    test/e2e.sh     # systemd --user, curl with HTTP/3, ports 28080/28443

## See also

[hostgate](https://github.com/tarasglek/hostgate): drops connections for unknown host names (TLS SNI, HTTP Host) in the kernel,
so most scanners never wake it. Attach it to the `.socket` unit's cgroup, not the service's: systemd creates the
listeners there. Units and what still wakes Caddy (HTTP/3, split hellos, requests without Host):
[Socket-activated Caddy](https://github.com/tarasglek/hostgate#socket-activated-caddy-caddy-idle-exit).

MIT
