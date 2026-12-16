# Feladat: a Vela repó auditja (0–2. fázis)

Tapasztalt Go reviewerként auditáld ezt a repót (github.com/tamas-labs/vela) három szempontból:

1. Mennyire felel meg a 0–2. fázis specifikációjának (lent, a „Specifikáció” részben).
2. Mennyire felel meg a modern kódolási elveknek.
3. Mennyire modern Go alkalmazás (Go 1.27).

A projekt: torrent démon egy Synology DS218play NAS-ra (arm64, 1 GB RAM, DSM 7.4.1), REST API-val és később React Native klienssel. A memóriacél: a démon RSS-e 3 egyidejű letöltés mellett is 150 MB alatt marad.

## Szabályok

- Csak olvass és futtass. Kódot ne módosíts, ne commitolj, ne nyiss issue-t vagy PR-t. Egyetlen fájlt hozz létre: docs/audit/2026-12-15-phase-0-2.md.
- Minden állításodat bizonyítsd: fájl:sor hivatkozással vagy egy parancs kimenetével. Ne csak a kódot olvasd: ahol lehet, futtasd a teszteket és az eszközöket.
- Amit itt nem lehet ellenőrizni (pl. kézi próba a NAS-on, GitHub branch-védelem), azt jelöld ❓-lel, és írd le, mi kellene hozzá.
- A CLAUDE.md szabályai is követelmények: ahol a kód eltér tőlük, az eltérés.
- Ha a kód tudatosan tér el a specifikációtól (commitüzenet, komment vagy PR indokolja), jelöld ⚠️ „tudatos eltérés”-ként, és értékeld az indokot.
- A jelentés nyelve magyar, a kód- és parancsnevek eredeti formájukban.

## 1. lépés: eszközök futtatása

Futtasd le, és rögzítsd az eredményt (siker vagy hiba, a lényeges kimenet):

- go version; a go.mod go és toolchain sora
- go build ./...
- CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/vela-arm64 ./cmd/vela, majd file /tmp/vela-arm64
- go vet ./...
- go test -race -count=1 ./... és go test -cover ./... (csomagonkénti lefedettség)
- golangci-lint run (a repó konfigjával)
- go fix -diff ./... (csak megjelenítés, ne alkalmazd: ezek a modernizer javaslatok)
- govulncheck ./... (ha nincs telepítve: go run golang.org/x/vuln/cmd/govulncheck@latest ./...)
- go mod tidy -diff
- make build, make build-arm64, make test, make lint, make fmt, majd git status (nem maradhat változás)
- Olvasd el a CI workflow-t, és vesd össze a fenti lépésekkel.

Ha egy parancs a környezet miatt nem fut le (pl. nincs hálózat), írd le, és folytasd.

## 2. lépés: specifikáció-megfelelés

Minden pontot értékelj: ✅ teljesül, ⚠️ részben vagy tudatos eltérés, ❌ hiányzik vagy hibás, ❓ itt nem ellenőrizhető.

## 3. lépés: modern kódolási elvek

Értékeld, konkrét példákkal:

- Architektúra: a függőségek iránya api → service → engine / store. A service a motort csak az Engine interfészen át éri el. Nincs körkörös import. Az interfészek kicsik, és a használó oldalon vannak.
- Felelősségek: rövid, egy célú függvények; nincs mindent tudó struktúra; függőséginjektálás konstruktorral; nincs globális állapot és mellékhatásos init().
- Hibakezelés: %w csomagolás, errors.Is és errors.As; dokumentált sentinel hibák; nincs elnyelt hiba; nincs panic a normál útvonalon; a hibaüzenetekben van kontextus.
- Párhuzamosság: minden goroutine-nak van gazdája és leállítása (context vagy Close); nincs szivárgás; nincs adatverseny; a pufferek korlátosak; az időzítők és tickerek leállnak.
- Erőforrások: a fájlok, az adatbázis és a torrent kliens lezárása; a defer helyes használata, a Close hibájának kezelésével ott, ahol számít.
- Biztonság: útvonal-bejárás és symlink elleni védelem; törlés csak a torrent saját fájljaira; titok nem kerül naplóba; a bemenetek ellenőrzése; fájljogosultságok.
- Konfiguráció: alapértékek, érvényesítés, érthető hibaüzenetek; a config.schema.json és a kód szinkronban van.
- Tesztek: táblázatos tesztek; t.Parallel() ahol biztonságos; nincs time.Sleep alapú, ingadozó várakozás; t.TempDir() és t.Context(); nincs külső hálózati függőség; a hibás ágak is tesztelve vannak; lefedettség a kritikus csomagokban (service, store, engine, config).
- Olvashatóság: godoc minden exportált azonosítón, beszédes nevek, nincs halott kód; a TODO-k listája.
- Teljesítmény és memória (1 GB RAM): nincs felesleges allokáció gyakran futó kódban, nincs korlátlan gyorsítótár vagy sor, a mintavételezés gyakorisága ésszerű.
- Repó-higiénia: commitok Conventional Commits szerint, branch- és PR-minta a CLAUDE.md szerint, naprakész README.

## 4. lépés: modern Go (Go 1.27)

Keresd meg, hol használ a kód régi idiómát, ahol van modernebb:

- go.mod: friss go direktíva; a fejlesztői eszközök (pl. golangci-lint, oapi-codegen) tool direktívával rögzítve (go get -tool), nem tools.go trükkel.
- A go fix -diff javaslatai: hány van, és milyen típusúak.
- Standard könyvtár: log/slog, errors.Join, slices és maps, min és max, for range n, strings.Cut, context.AfterFunc és WithoutCancel, os.Root, a net/http mintás routingja, sync.WaitGroup.Go, a testing újdonságai (t.Context(), b.Loop(), t.Chdir()), és a testing/synctest az időfüggő kódhoz (mintavételező, letöltési sor).
- Iterátorok (iter.Seq, range-over-func) ott, ahol listák átadásánál természetesek, erőltetés nélkül.
- Generikusok, a Go 1.27 generikus metódusaival együtt: csak ahol duplikációt szüntetnek meg.
- JSON: ha az encoding/json/v2 érdemi előnnyel járna, jelezd, de ne követeld.
- Goroutine-szivárgás: van-e rá teszt (goleak vagy a goroutine leak profil).

Minden javaslatnál jelöld: ✨ ajánlott vagy 💡 opcionális.

## Kimenet: docs/audit/2026-12-15-phase-0-2.md

1. Összefoglaló: 3–5 mondat, és mindhárom szempontra egy 1–10-es pontszám, egy mondatos indoklással.
2. Eszközfuttatások táblázata: parancs | eredmény | megjegyzés.
3. Spec-megfelelés táblázata: issue | követelmény | állapot | bizonyíték (fájl:sor vagy parancs) | megjegyzés.
4. Kódminőségi megállapítások súlyosság szerint (Kritikus, Magas, Közepes, Alacsony). Mindegyiknél: hol, mi a gond, miért számít, javasolt javítás.
5. Modern Go javaslatok (✨ / 💡), példával.
6. Javasolt issue-k, két csoportban: „a 3. fázis előtt javítandó” és „később”. Mindegyiknél cím, cél, elfogadási feltételek checkboxokkal, hogy közvetlenül felvihetők legyenek a GitHubra.
7. Nem ellenőrizhető pontok (❓), és hogy mi kellene hozzájuk.

A végén a chatben csak rövid összefoglalót adj: a három pontszámot, a kritikus és magas súlyosságú megállapítások számát, és a jelentés útvonalát.

---

# Specifikáció (0–2. fázis)

## Általános

- G1. Modul: github.com/tamas-labs/vela. A bináris neve vela.
- G2. Nincs CGO; az arm64 build statikus.
- G3. Rétegek: internal/config, internal/engine (+ engine/anacrolix, engine/fake, enginetest), internal/store (+ store/sqlite), internal/service, internal/api (a 3. fázisig lehet üres). A függőségek iránya: api → service → engine / store.
- G4. Naplózás log/slog-gal; a context.Context az első paraméter; a hibák %w-vel csomagolva; nincs globális állapot.
- G5. Új külső függőség csak a PR-ben indokolva. Várt függőségek: anacrolix/torrent, egy YAML könyvtár, modernc.org/sqlite; tesztben esetleg goleak.

## 0. fázis – Projekt alapok

- 0.1 Repo és modul. A mappák a G3 szerint, csomagonként doc.go-val; továbbá api/, deploy/synology/, scripts/, Makefile, CLAUDE.md. Van .gitignore (dist/, data/, .env), .editorconfig, README, LICENSE (MIT). Elfogadás: go build ./... hibátlan; a go run ./cmd/vela --version kimenete „vela dev”.
- 0.2 Makefile: build, build-arm64, test, lint, fmt, clean. A verzió git describe --tags --always --dirty, -ldflags "-X main.version=..." átadással. Arm64: GOOS=linux GOARCH=arm64 CGO_ENABLED=0, -trimpath, -s -w, kimenet: dist/vela-linux-arm64. Elfogadás: a file parancs szerint ARM aarch64, statikusan linkelt; a --version a git verziót írja ki.
- 0.3 Lint: .golangci.yml golangci-lint v2-höz; linterek: errcheck, govet, staticcheck, unused, ineffassign, misspell; formázók: gofumpt, goimports. Elfogadás: make lint hibátlan; make fmt után nincs diff.
- 0.4 CI (GitHub Actions): push (main) és PR esetén fut; setup-go a go-version-file: go.mod beállítással; go vet, golangci-lint, go test -race ./..., make build-arm64, artifact feltöltés. (A branch-védelem ❓.)
- 0.5 CLAUDE.md, benne: cél, célplatform (arm64, 1 GB RAM, memóriatudatos kód), architektúra és függőségi irány, parancsok, szabályok (nincs CGO; új függőség csak indokolva; minden változáshoz teszt; ctx az első paraméter; %w; slog; nincs globális állapot; az OpenAPI leírás és a konfigséma a kóddal együtt változik; a generált kódot kézzel nem szerkesztjük), munkamenet (issue = branch = PR, Closes #N, Conventional Commits), „kész, ha” feltételek.
- 0.6 Alkalmazásváz. internal/config: Config struktúra; sorrend: alapérték < YAML fájl (--config) < környezeti változó (VELA\_ előtag). Mezők: ListenAddr, DataDir, DownloadDir, LogLevel, LogFormat (text vagy json). Indításkor a mappák léteznek vagy létrehozhatók, és írhatók. config.schema.json a konfigurációhoz, és egy teszt, amely szerint a példa konfig megfelel neki. A main-ben: slog beállítása, signal.NotifyContext SIGINT-re és SIGTERM-re, indítási naplósor verzióval és konfiggal (titok nélkül), „stopped” naplósor. Elfogadás: tesztek a sorrendre és a hibás konfigra; Ctrl+C-re 1 másodpercen belül, 0-s kóddal leáll (motor nélkül); hibás konfignál érthető hibaüzenet és nem 0-s kód.
- 0.7 Első futtatás a NAS-on: deploy/synology/README.md (SSH, a vela felhasználó, /volume1/apps/vela/); scripts/deploy.sh (NAS_HOST, NAS_USER; többször is hibátlanul fut). Az üresjárati RSS mérése ❓.

## 1. fázis – Motor réteg

- 1.1 Engine interfész. Típusok: InfoHash; State (metadata, queued, downloading, seeding, paused, error); AddRequest (magnet vagy .torrent bájtok, SavePath, Paused); Status (név, állapot, méret, kész bájtok, haladás, le- és feltöltési sebesség, peerek, mentési hely, hozzáadás ideje, hiba). Metódusok: Add, Get, List, Pause, Resume, Remove(ctx, hash, deleteFiles), Close, és a 2.3 óta MetaInfo(ctx, hash). Hibák: ErrNotFound, ErrAlreadyExists, ErrInvalidInput. Közös szerződésteszt (enginetest), amelyet a fake és a valódi motor is futtat. Elfogadás: godoc; az internal/engine nem importálja az anacrolixot.
- 1.2 Kliens indítása. Konfig: PeerPort (alapérték 51413), MaxConnsPerTorrent (alapérték 25), DHT (alapérték be). Seedelés engedélyezve; a darabnyilvántartás (bolt) a DataDir alatt; az anacrolix naplói slog-ba mennek, a LogLevel szerint. Elfogadás: TCP és UDP porton figyel; Ctrl+C-re 5 másodpercen belül leáll; teszt: indítás és leállítás után nem marad goroutine.
- 1.3 Hozzáadás. Torrentenkénti fájlalapú tárolás; a SavePath kötelező és abszolút. Az Add nem vár a metaadatra, és metadata állapottal tér vissza. Duplikáltnál ErrAlreadyExists, hibás bemenetnél ErrInvalidInput. Elfogadás: integrációs teszt két, a teszten belüli klienssel (kb. 10 MB generált fájl), a CI-ban 60 másodpercen belül; a letöltött fájl bájtra egyezik, és csak a SavePath alá kerül.
- 1.4 Állapot. Másodpercenkénti mintavételező mozgóátlaggal a sebességhez. Állapot: nincs metaadat → metadata; szüneteltetve → paused; teljes → seeding; egyébként downloading; tárolási hiba → error. A List a hozzáadás ideje szerint rendez, és nem blokkol. A mintavételező a Close-zal leáll. Elfogadás: az állapotok sorrendje metadata → downloading → seeding; a haladás nem csökken, és 1,0-nál végződik; letöltés közben a sebesség > 0.
- 1.5 Szünet, folytatás, törlés. A Pause a letöltést és a feltöltést is leállítja. A Remove deleteFiles=true esetén csak a torrent saját fájljait törli, és az általa létrehozott, kiürült mappákat; a SavePath-ot soha. A SavePath-on kívüli útvonal törlését (pl. ../) visszautasítja. Elfogadás: szünet után 5 másodpercig nincs adatforgalom; ugyanabban a mappában egy idegen fájl érintetlen marad; nem létező torrentnél ErrNotFound.
- 1.6 Mentési hely a letöltési gyökéren belül. A DownloadDir a gyökér (alapérték /volume1/downloads). service.Add(ctx, forrás, relatívÚtvonal): üres útvonalnál a gyökérbe tölt; a hiányzó almappákat létrehozza. Az útvonal relatív, tisztított, és nem lép ki a gyökérből sem ..-tal, sem symlinkkel (os.Root). ListFolders(ctx, relatívÚtvonal). A service a relatív útvonalat tárolja. Elfogadás: táblázatos teszt, ahol a Filmek és a Sorozatok/X/S01 elfogadott, a ../etc, a /etc, a Filmek/../../x és a kifelé mutató symlink elutasított; ha a gyökér hiányzik vagy nem írható, a démon nem indul el.
- 1.7 Letöltési sor. MaxActiveDownloads (alapérték 3), futás közben is állítható (SetMaxActiveDownloads). A limit feletti torrent szüneteltetve kerül a motorba, a service queued állapotot mutat. Aktív a metadata és a downloading; a seeding nem számít bele. FIFO sorrend; a kézzel szüneteltetett torrentet a sor nem indítja újra. Elfogadás: 1-es limitnél a második torrent csak az első befejezése után indul; a seedelők nem korlátoznak; a limit emelése azonnal elindít egy várakozót.
- 1.8 Fejlesztői CLI: cmd/vela-dev; ugyanabból a konfigból, folyamaton belül fut. Használat: vela-dev --dest Filmek/Teszt "magnet:...". Másodpercenkénti állapotsor; a letöltés végén kilép, vagy a --seed kapcsolóval tovább seedel. A NAS-próba és a csúcs-RSS ❓.

## 2. fázis – Perzisztencia

- 2.1 SQLite. Az internal/store/sqlite database/sql-t és a modernc.org/sqlite meghajtót használja. PRAGMA-k: journal_mode=WAL, synchronous=NORMAL, foreign_keys=ON, busy_timeout=5000, kicsi cache_size (kb. 2 MB). SetMaxOpenConns(1). Beágyazott SQL migrációk a PRAGMA user_version alapján, migrációnként egy tranzakcióban. Az adatbázis: DataDir/vela.db. Elfogadás: üres mappában létrejön a séma; a migráció nem fut le kétszer; hibás migrációnál visszagördül, és a démon nem indul el; az arm64 build CGO nélkül készül.
- 2.2 Séma és Store. A torrents tábla: info_hash (PK), name, magnet, metainfo (BLOB), save_path (relatív), paused, queue_pos, added_at (UTC, RFC 3339), completed_at, last_error, és CHECK (magnet IS NOT NULL OR metainfo IS NOT NULL). A settings tábla: key (PK), value. A Store metódusai: CreateTorrent, GetTorrent, ListTorrents (sorrend szerint), SetPaused, SetMetainfo, SetCompleted, SetError, DeleteTorrent, GetSetting, SetSetting. Hibák: ErrNotFound, ErrAlreadyExists. Elfogadás: minden metódushoz teszt valódi, ideiglenes SQLite fájllal, a hibás esetekkel együtt; az időpontok UTC-ben.
- 2.3 A service és a tár. Előbb a tár, utána a motor; ha a motor hibát ad, a sor törlődik. A Remove előbb a motorból, utána az adatbázisból töröl; a sor akkor is törlődik, ha a motor nem ismeri a torrentet. A pause jelző mentődik. A metaadat megérkezésekor a metainfo és a név egyszer mentődik (Engine.MetaInfo). A completed_at egyszer mentődik, hibánál a last_error. queue_pos = eddigi maximum + 1. A SetMaxActiveDownloads a settings táblába ment, és indításkor felülírja a konfigot. A service író műveletei mutexszel sorba rendezve. Elfogadás: tesztek a fake motorral és valódi SQLite-tal; nem marad árva sor; a metainfo mentődik.
- 2.4 Visszaállítás. Sorrend: adatbázis és migráció → motor → torrentek a queue_pos szerint. Ha van metainfo, abból, különben a magnetből. A mentési hely (gyökér + relatív útvonal) újra ellenőrizve. A szüneteltetett torrent szüneteltetve marad, a többi a soron át indul; a kész torrent újraletöltés nélkül seedel. Ha egy kész torrent fájljai eltűntek, error állapot („a fájlok hiányoznak”), automatikus újraletöltés nélkül. Egy hibás sor error állapotba kerül, a többi torrent elindul. Elfogadás: újraindítás után egy bájt sem töltődik le újra; a szünet és a sor sorrendje megmarad; mentett metainfo esetén DHT és tracker nélkül is visszaáll; törölt fájl esetén error állapot.
- 2.5 Leállás és összeomlás. SIGTERM vagy SIGINT után a service ErrShuttingDown hibát ad, és legfeljebb 10 másodpercig vár a futó műveletekre; utána lezárja a motort, majd az adatbázist (WAL checkpoint). Elfogadás: automata teszt (SIGTERM letöltés közben, újraindítás, a letöltés folytatódik); a teljes leállás 15 másodpercen belül lezárul, és az időtartam naplózva van. A kill -9 próba a NAS-on ❓.
