# NAS torrent kliens – fejlesztői terv

Dec 13, 2026 · @Tamás BALINT

## Cél és hatókör

A cél egy saját, könnyű torrent démon (neve Vela, a bináris: `vela`) a DS218play-re. Ez váltja ki a DSM 7.4.1 alatt nem működő Download Station-t. REST API-n keresztül vezérelhető, a kliense egy React Native app.

**MVP – ez kell az első használható verzióhoz:**

- magnet link és .torrent fájl hozzáadása
- torrentlista haladással, sebességgel és állapottal
- szüneteltetés, folytatás, törlés (a fájlokkal vagy nélkülük)
- az állapot megmarad a démon vagy a NAS újraindítása után
- egyszerű API-kulcsos védelem

**Később:** sebességlimit, seed-arány és seed-idő limit, figyelt mappa, értesítések, ütemezés.

**Nem része:** torrentkereső, médiaszerver és webes felület a Vela démonon belül. A médiaszervert és a webes felületet a 9. fázis külön szolgáltatásként tervezi.

## Célplatform és korlátok

A szűk keresztmetszet az 1 GB RAM, ezért minden döntés a kis memóriahasználatot és az egyetlen, függőség nélküli binárist szolgálja.

| Tényező | Érték | Következmény |
| --- | --- | --- |
| Gép | Synology DS218play | — |
| CPU | Realtek RTD1296, 4 mag, ARMv8 (arm64) | `GOARCH=arm64` build |
| RAM | 1 GB | cél: a démon 150 MB alatt marad, a párhuzamos torrentek száma korlátozott |
| OS | DSM 7.4.1 (Linux) | natív bináris, nincs Docker és nincs DSM-csomag az MVP-ben |
| Tárolás | megosztott mappa, pl. `/volume1/downloads` | külön, nem root felhasználó írási joggal |
| Hálózat | otthoni router mögött | a torrent porthoz port-forward kell, az API-t nem tesszük ki az internetre |

CGO nélkül építünk (`CGO_ENABLED=0`), hogy a cross-compile egy paranccsal menjen a fejlesztői gépen.

## Architektúra

A szerver egy Go folyamat a NAS-on, négy belső réteggel. A torrenteket alapból egy mellette futó qBittorrent (`qbittorrent-nox`) kezeli, amelyet a Vela a helyi WebAPI-n át vezérel; a másik motor, az anacrolix, a Vela folyamatán belül fut. A mobilapp ebből csak a REST API-t látja.

![Diagram: Az app csak a REST API-val beszél, a motor a service réteg mögött marad (Vela architektúra · 4 réteg a NAS-on)](images/chart-06832ea7f6451fc8.png)

+ DS218play · DSM 7.4.1
  + REST API (highlighted) · net/http · JSON · /api/v1
  + Service réteg · üzleti logika, limitek
  + Engine interfész · qbittorrent-nox vagy anacrolix
  + Állapottár · torrentlista, beállítások · SQLite
  + Letöltési mappa · /volume1/downloads
+ React Native app · telefon, otthon vagy VPN-en át
+ Internet · peerek, DHT, trackerek
+ React Native app → REST API: JSON + X-API-Key
+ REST API → Service réteg
+ Service réteg → Engine interfész
+ Service réteg ↔ Állapottár
+ Engine interfész → Letöltési mappa: fájlok
+ Engine interfész ↔ Internet

A függőségek felülről lefelé mutatnak: az API a service-t hívja, a service a motort és az állapottárat. Így a motor cserélhető, és a tesztekben mockolható. A motort az `Engine` konfigmező választja ki (`qbittorrent` vagy `anacrolix`), és mindkettőre ugyanaz a szerződésteszt fut.

## Technológiai stack

A szerver tisztán Go-ban készül, külső webes keretrendszer nélkül. A torrent protokollt a qBittorrent vagy az anacrolix/torrent könyvtár adja.

| Réteg | Választás | Miért |
| --- | --- | --- |
| Nyelv | Go (aktuális stabil) | egy statikus bináris, egyszerű arm64 cross-compile |
| Torrent motor | qBittorrent (qbittorrent-nox 5.x, a helyi WebAPI-n át) | az alapértelmezett motor, mert az nCore csak engedélyezett klienst fogad el (2b. fázis) |
| Második motor | [github.com/anacrolix/torrent](https://pkg.go.dev/github.com/anacrolix/torrent) | a Vela folyamatán belül fut, más program nem kell hozzá |
| Adattárolás a motorban | fájlalapú storage + bolt piece completion | CGO nélkül működik |
| HTTP | `net/http` (mintás routing) | nincs szükség keretrendszerre |
| Saját állapot | SQLite, pure-Go meghajtóval (`modernc.org/sqlite`) | a népszerűbb megoldás, CGO nélkül is fut |
| Konfiguráció | környezeti változók + YAML fájl | egyszerű a NAS-on is; egy JSON Schema ad hozzá szerkesztői kiegészítést és ellenőrzést |
| Naplózás | `log/slog` | standard könyvtár |
| API leírás | OpenAPI 3 (`api/openapi.yaml`) | egyetlen forrás: ebből generálódik a Go szerver váza (oapi-codegen) és a mobilkliens típusai |
| Mobilkliens | React Native (Expo) + TypeScript | Android és iOS egy kódból |
| Élő frissítés | előbb polling, később SSE | az MVP-hez nem kell push |

## Repo struktúra

A szerver a szokásos Go elrendezést követi. A motor egy interfész mögé kerül, így az API és az üzleti logika valódi torrent nélkül is tesztelhető.

```
vela/
├── cmd/vela/main.go      # belépési pont, konfig betöltése, leállítás
├── internal/
│   ├── config/               # env + YAML konfiguráció
│   ├── engine/               # Engine interfész, qBittorrent WebAPI kliens, anacrolix/torrent wrapper
│   ├── store/                # saját állapot (torrentlista, beállítások)
│   ├── service/              # üzleti logika: add, pause, remove, limitek
│   └── api/                  # HTTP handlerek, middleware, DTO-k
├── api/openapi.yaml          # az API szerződése
├── deploy/synology/          # indító script, telepítési leírás
├── scripts/                  # build-arm64.sh, deploy.sh
├── Makefile
└── CLAUDE.md                 # utasítások a Claude Code-nak
```

A React Native app külön repóban, külön projektként készül.

## Fejlesztési fázisok

A fejlesztés tíz fázisban halad (0–9.). Minden fázis végén van valami, ami a NAS-on vagy a telefonon ki is próbálható. A 0–4. fázis adja az MVP-t. A 2. és a 3. fázis közé kerül egy 2b. fázis: a qBittorrent motor, az nCore szabályai miatt.

0. **Projekt alapok** – repo, `go.mod`, `CLAUDE.md`, Makefile, golangci-lint, CI (teszt + arm64 build).
1. **Motor réteg** – az anacrolix kliens indítása konfigból; hozzáadás, lista, szünet, folytatás, törlés az `Engine` interfész mögött. Célmappa torrentenként, letöltési sor beállítható limittel. Egy egyszerű CLI-vel tesztelve.
2. **Perzisztencia** – a torrentlista és az állapot mentése, újraindításkor visszatöltés, szabályos leállás (SIGTERM).
3. **REST API** – végpontok, API-kulcsos middleware, egységes hibaformátum, OpenAPI leírás.
4. **Telepítés a NAS-ra** – arm64 build, deploy script, indítás boot-kor, naplók, jogosultságok. Utána többnapos éles próba.
5. **Kényelmi funkciók** – sebességlimit, seed-arány és seed-idő limit, figyelt mappa, a letöltési limit állítása az API-n.
6. **React Native kliens** – lista, hozzáadás (magnet megnyitása, megosztás az appba), részletek, szerver beállítása (cím + API-kulcs).
7. **Élő frissítés és értesítések** – SSE a szerveren, értesítés befejezett letöltésről.
8. **Más platformok** – Ubuntu, Debian, macOS és Windows: platformréteg, fsnotify alapú figyelt mappa, szolgáltatásként futás, kiadás goreleaserrel.
9. **Webes médiaszerver** – külön szolgáltatás (React + Express): a Vela letöltései és a korábbi fájlok listája borítóval, lejátszás a böngészőben, a Jellyfin kiváltására.

Kibontott fázisok: 0. fázis – Projekt alapok · 1. fázis – Motor réteg · 2. fázis – Perzisztencia · 2b. fázis – qBittorrent motor · 3. fázis – REST API · 4. fázis – Telepítés a NAS-ra · 5. fázis – Kényelmi funkciók · 6. fázis – React Native kliens · 7. fázis – Élő frissítés és értesítések · 8. fázis – Más platformok · 9. fázis – Webes médiaszerver

## REST API vázlat

Az API verziózott (`/api/v1`), JSON-t használ, és minden kéréshez `X-API-Key` fejléc kell. A torrentet az infohash azonosítja.

| Metódus | Útvonal | Leírás |
| --- | --- | --- |
| GET | `/api/v1/health` | élő-e a démon (kulcs nélkül is) |
| GET | `/api/v1/torrents` | lista: név, méret, haladás, sebesség, állapot |
| POST | `/api/v1/torrents` | hozzáadás: magnet (JSON) vagy .torrent (multipart) |
| GET | `/api/v1/torrents/{id}` | egy torrent részletei |
| GET | `/api/v1/torrents/{id}/files` | fájlok és haladásuk |
| POST | `/api/v1/torrents/{id}/pause` | szüneteltetés |
| POST | `/api/v1/torrents/{id}/resume` | folytatás |
| DELETE | `/api/v1/torrents/{id}?deleteFiles=true` | törlés, opcionálisan a fájlokkal |
| GET | `/api/v1/stats` | össz-sebesség, peerek, szabad hely |
| GET, PATCH | `/api/v1/settings` | limitek és letöltési mappa (5. fázis) |
| GET | `/api/v1/events` | SSE eseményfolyam (7. fázis) |

A részletes és frissített végpontlista (újraletöltés, mappák) itt van: 3. fázis – REST API

Hibánál egységes válasz jön: `{"error": {"code": "...", "message": "..."}}`, a megfelelő HTTP státuszkóddal.

## Build és telepítés a NAS-ra

A bináris a fejlesztői gépen készül, és SSH-n kerül a NAS-ra. A NAS-on nem kell Go.

```
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -trimpath -ldflags="-s -w" -o dist/vela ./cmd/vela
```

1. A DSM-ben be kell kapcsolni az SSH-t, és létre kell hozni egy külön felhasználót (pl. `vela`) írási joggal a letöltési mappára.
2. Helyek: bináris és konfig a `/volume1/apps/vela/` mappában, állapot és naplók a `data/` almappában.
3. Indítás: systemd szolgáltatás (részletek a 4. fázis lapján); tartalékként a DSM Feladatütemező indítja el ugyanezt a szolgáltatást.
4. Frissítés: a `scripts/deploy.sh` SSH-n felmásolja az új binárist, leállítja a régit, menti az adatbázist, majd elindítja az újat; ha az nem indul el, visszaáll az előzőre.
5. Hálózat: a torrent port (TCP + UDP) port-forwardolva a routeren. Az API csak az otthoni hálózaton vagy VPN-en át érhető el.

## Tesztelés

Minden issue akkor kész, ha a hozzá tartozó tesztek zöldek a CI-ban. A Claude Code-nak ez a legfontosabb visszajelzés.

- **Unit:** a `service` réteg egy mockolt `Engine` interfésszel.
- **API:** `net/http/httptest`, minden végponthoz sikeres és hibás eset.
- **Integráció:** két anacrolix kliens a teszten belül, az egyik seedel egy generált kis fájlt, a másik letölti. Nincs hálózati függőség. A qBittorrent motor tesztjei a CI-ban egy valódi, rögzített verziójú qbittorrent-nox ellen is futnak.
- **NAS-on:** többnapos próba, közben a memória (RSS) és a CPU figyelése; újraindítás közben futó letöltéssel.
- **CI:** `go vet`, golangci-lint, `go test -race ./...`, arm64 build.

## Munkamódszer Claude Code-dal

A munka menete: doksi → fázis kibontása → issue-k → Claude Code PR → review → merge. Egy issue egy kicsi, önállóan tesztelhető lépés; fázisonként nagyjából 3–8 issue lesz.

**A `CLAUDE.md` tartalma (a 0. fázisban készül):** a projekt célja és célplatformja; a rétegek és a függőségük iránya; a build és teszt parancsai; szabályok (nincs CGO, új függőség csak indokolva, minden változáshoz teszt, az OpenAPI leírás együtt változik a kóddal).

**Issue-sablon:**

```markdown
## Cél
Egy mondat: mit tud a rendszer, ha ez kész.

## Háttér
Melyik fázis, mire épül, hivatkozás a doksi szakaszára.

## Elvárt viselkedés
- ...

## Elfogadási feltételek
- [ ] ...
- [ ] tesztek a CI-ban zöldek

## Nem része
- ...

## Érintett csomagok
internal/...
```

## Nyitott kérdések

Ezeket a megfelelő fázis kibontása előtt kell eldönteni.

- [ ] Saját állapottár: bbolt vagy pure-Go SQLite? (2. fázis). Válasz: Amelyiknek nagyobb a népszerűsége.
- [ ] Honnan érjük el az API-t otthonról távol: csak LAN, VPN (Tailscale vagy WireGuard), esetleg reverse proxy? (3. fázis)- Válasz: Csak belső hálózat. Max egy VPN.
- [ ] Melyik megosztott mappa lesz a letöltési mappa, és milyen jogosultságokkal? (4. fázis). Válasz: A letöltési mappát meg kell tudni adni a letöltéshez. Pl a filmek a filmek könyvtárba kerüljenek, a sorozatok meg a sorozatokba.
- [ ] Hány párhuzamos aktív torrent a reális cél 1 GB RAM mellett? (4. fázis, mérés alapján). Válasz: Ide mérés kell. Amit tudok, hogy a seedelédnél a Download Station esetében nem volt limit. De a letöltésnél jó lenne ha lenne egy érték, amit a beállítások között tudok megadni. Kezdetnek: 3 vagy 5 letöltés egyszerre.
- [ ] Monorepo `mobile/` mappával, vagy külön repo a React Native appnak? (6. fázis). Válasz: A React Native app egy kölön repó, külön project.
- [ ] Kell-e az app mellett egyszerű webes felület is?. Válasz: Mivel RESTAPI ezért később bármikor lehet rá írni egyet. De egyelőre nem tervetem. Azóta eldőlt: a 9. fázis külön szolgáltatásként (`vela-media`) ad webes felületet, amely csak listáz és lejátszik.
