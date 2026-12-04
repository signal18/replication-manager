# The IPv6 forward of an app (`app-ipv6-forward-ports`)

## Why

Manticore listens on IPv4 only: no build parses an IPv6 address in `listen` (32.1.3, the latest release,
and dev-32.2.4, tested 03/12: `[::]:9306:mysql`, `[::1]:9306:mysql`, the container's own bracketed address,
and the image's `$ip` alias, which `hostname -i` gives as the IPv6 address, all stop searchd with "invalid
listen format (too many fields)"; a bare port binds IPv4 only). On an IPv6-only infrastructure
(RapidSpace: the containers have a public IPv6 address and no IPv4 one), the app answered nothing.
Its product monitor failed with `connection refused` (APPERR013), and the manticore1 app of the analytic child
stayed Failed with a healthy container (seen 03/12, the container listening on `0.0.0.0:9306/9308/9312`).

## What

- **The app key** `app-ipv6-forward-ports` (`config.AppConfig.AppIPv6ForwardPorts`): the ports to forward,
  separated by spaces or commas, 1-65535, at most 8, without duplicates (`ParseAppIPv6ForwardPorts`). Empty means
  no forward. The `manticore` template of cloud18-templates sets `9306 9308 9312`. The app setter
  (`app_set.go`) refuses an invalid value. The GUI field is on the app page, Overview, "IPv6 forward ports".
- **The cluster switch** `prov-app-ipv6-forward` (T14, default true, AddFlags, `switch`/`set` cases in
  api_cluster.go, GUI Settings, Dynamic config, "App IPv6 Forward"). Off, no app of the cluster gets the sidecar.
- **The sidecar** (decided 03/12, Stéphane: a socat relay): a container of the pinned image
  `alpine/socat:1.8.1.1` in the app's network namespace. It waits up to two minutes for the namespace's
  global IPv6 addresses, then runs one
  `socat TCP6-LISTEN:<port>,bind=[<address>],fork,reuseaddr,max-children=128 TCP4:127.0.0.1:<port>` per
  address and port. It binds each address, never `[::]`: a socket on `[::]` is dual-stack and collides with the
  image's own `0.0.0.0` listener ("Address already in use", tested on RapidSpace with the same image). With no
  IPv6 address (an IPv4 network) it idles. It exits when every relay has died, so the orchestrator sees it down.
  The script has no `{` or `}` (an OpenSVC reference) and no line break (`validateAppServiceSections`).
- **When**: the service definition carries it, so a provision or a reprovision of the app applies a change of
  either key.

## Orchestrators (T7, ORCHESTRATOR_INTERFACE.md)

What is forwarded, and the script, are backend-neutral (`appIPv6ForwardPorts`, `appIPv6ForwardScript` in
`cluster/app_ipv6_forward.go`). Each backend that provisions apps renders them in its own service shape:

| Backend | Rendering |
|---|---|
| OpenSVC (docker, podman) | `container#v6fwd`, `netns = container#01` (`openSVCAppIPv6ForwardSection`, added by `openSVCAppTemplateSectionMap`) |
| Kubernetes | the same script as a sidecar container of the app's pod (one network namespace per pod); not needed on a dual-stack cluster. Its `ProvisionAppService` is the unsupported adapter today: it takes the same two functions when apps are provisioned there |
| localhost, on-premise, Proxmox, SlapOS | repman provisions no app service: nothing to render |

## Tests

`cluster/app_ipv6_forward_test.go`: the parser (ports, duplicates, the cap, an injection refused), the section
(namespace, image, command, no braces or line break), and the three ways to have no section (cluster switch off,
no port, a service that is not made of containers). Live: manticore1 of the RapidSpace analytic child, reprovisioned
through the API.
