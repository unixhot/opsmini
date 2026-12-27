# Agent Mesh

OpsMini bettet das Go-SDK von [Agent Mesh](https://github.com/google/agentmesh) ein: Nach dem Verbinden mit OpsAnt tritt es automatisch dem Mesh bei und veröffentlicht einen A2A-Betriebsagenten sowie ein MCP-Toolset, die andere Mitglieder entdecken, delegieren und aufrufen können.

Extra zu konfigurieren gibt es nichts — OpsAnt wie gewohnt verbinden. Ohne OpsAnt (oder mit einem Gegenüber ohne Mesh-Unterstützung) wird das Mesh gar nicht gestartet: kein Verzeichnis, keine Verbindung, kein Port, alle anderen Funktionen bleiben unverändert.

## Was Sie nach dem Verbinden bekommen

| Dienstname | Typ | Beschreibung |
|---|---|---|
| `a2a://opsmini.<Hostname>` | A2A Agent | Nimmt von anderen Mitgliedern delegierte Betriebsaufgaben an und führt sie über den lokalen KI-Agenten aus |
| `mcp://opsmini.<Hostname>-mcp` | MCP-Toolset | Mesh-Abbild von `/mcp` des Panels, veröffentlicht nach dem Schalter „MCP Server“ |

Drei Wege zum Verbinden:

- Installationsparameter: `--server-addr <opsant-ip>:4507 --server-token <token>` (Windows: `-ServerAddr` / `-ServerToken`)
- Panel „Einstellungen → Mit OpsAnt verbinden“: Adresse und Token eintragen und speichern
- Hosts, die bereits mit OpsAnt verbunden sind, treten automatisch bei, wenn die Control Plane Mesh unterstützt — keine Neueingabe nötig

Control-Plane-URL, Beitrittstoken, Dienstname, Labels und CA-Zertifikat liefert OpsAnt im Registrierungs-Ack. Im Panel gibt es keine eigene Mesh-Einstellung, und `config.yaml` erhält keine neuen Felder.

## Netzwerkanforderungen

- Nur **ausgehender** Zugriff auf OpsAnt wird benötigt:
  - `4507`: gRPC (Registrierung / Heartbeat)
  - `8012`: HTTPS / WSS (Agent-Mesh-Control-Plane und Router)
- **Es muss kein eingehender Port geöffnet werden**
- Knotenverkehr läuft über libp2p: direkt wenn möglich, sonst über den Router der Control Plane (Ende-zu-Ende-verschlüsselt)

## Ausführungsgrenze und Sicherheit

- Eingehende A2A-Aufgaben laufen nach der Unattended-Regel: Tools, die eine menschliche Bestätigung (Stufe confirm) brauchen, werden **direkt abgelehnt**, nur Lese- und automatische Tools sind erlaubt — eine Remote-Delegation kann die Freigabe nicht umgehen, um risikoreiche Schreibzugriffe auszuführen
- Das MCP-Toolset nutzt dieselben Einstellungen wie das Panel: bei ausgeschaltetem „MCP Server“ wird nichts veröffentlicht; risikoreiche Tools bleiben durch „Risikoreiche MCP-Aktionen erlauben“ (standardmäßig aus) begrenzt
- MCP umschalten oder das MCP-Token neu erzeugen veröffentlicht sofort neu — ohne Wiederverbinden oder Neustart
- Audit-Einträge für Remote-MCP-Aufrufe nennen den Aufrufer (`mesh:<principal>@<peer>`); A2A-Sitzungstitel tragen Aufruferinformationen zur Nachverfolgung
- Hat das Ziel-OpsMini kein KI-Modell konfiguriert, kommt eine klare Fehlermeldung „AI API Key nicht konfiguriert“ statt eines leeren Ergebnisses

## Status und Fehlersuche

Die Karte „Einstellungen → Mit OpsAnt verbinden“ zeigt einen gemeinsamen Status:

| Status | Bedeutung |
|---|---|
| Nicht verbunden (`stopped`) | Keine Adresse konfiguriert oder getrennt |
| Verbinde… (`connecting`) | gRPC-Verbindung wird aufgebaut |
| Teilweise verfügbar (`degraded`) | gRPC läuft, Mesh noch nicht bereit (`mesh.error` prüfen) |
| Verbunden (`ok`) | gRPC und Mesh sind gesund |
| Fehlgeschlagen (`failed`) | Verbindung fehlgeschlagen (`link_error` prüfen) |

Der eingeklappte Bereich „Erweitert“ zeigt Mesh-Dienstname, Knoten-ID, verbundene Router, Ablauf der Anmeldedaten und Fehler.

Häufige Probleme:

| Symptom | Ursache und Lösung |
|---|---|
| `degraded` mit 0 Routern | Knoten erreicht die Control Plane auf `8012` nicht: ausgehende Firewall / Security Group / laufende Control Plane prüfen |
| Fehler `Zertifikat` / `x509` | Das SAN des Control-Plane-Zertifikats deckt die vom Knoten genutzte IP nicht ab; `AGENTMESH_EXTERNAL_URL` auf dem OpsAnt-Host prüfen |
| `mcp_error` enthält `permission denied` | Die Control-Plane-Richtlinie erlaubt `mcp://opsmini.*` nicht; `policy.json` aktualisieren |
| Zielhost nicht online im Mesh | Gegenstelle läuft nicht, ist nicht mit OpsAnt verbunden oder auf der Control Plane offline / gesperrt |
| Delegation meldet „AI API Key nicht konfiguriert“ | Die Aufgabe hat den Executor der Gegenstelle erreicht, aber deren Panel hat kein KI-Modell konfiguriert |

Log-Schlüsselwörter: `mesh: joined control plane … as peer …`, `mesh: 加入 Agent Mesh 失败：…`

## Datenverzeichnis

Der Mesh-Zustand liegt in `<Datenverzeichnis>/mesh/` (Rechte `0700`):

| Datei | Beschreibung |
|---|---|
| `identity.key` | Ed25519-Privatschlüssel des Knotens — **Verlust bedeutet Identitätsverlust** |
| `credential.json` | Von der Control Plane ausgestellte Anmeldedaten, automatisch verlängert |
| `ca.pem` | Von OpsAnt gelieferte private CA |
| `agent.db` | Interner Zustand von meshnet |

**Trennen** im Panel (leere Adresse speichern) stoppt das Mesh und löscht das ganze Verzeichnis `mesh/`; die nächste Verbindung ist ein neuer Knoten. Nehmen Sie dieses Verzeichnis in Ihre Backups auf, wenn Neuinstallation oder Umzug die Identität erhalten sollen.
