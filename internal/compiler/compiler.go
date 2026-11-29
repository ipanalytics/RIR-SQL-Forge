package compiler

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ipanalytics/rir-sql-forge/internal/artifacts"
	"github.com/ipanalytics/rir-sql-forge/internal/db"
	"github.com/ipanalytics/rir-sql-forge/internal/downloader"
	"github.com/ipanalytics/rir-sql-forge/internal/parser"
	"github.com/ipanalytics/rir-sql-forge/internal/sources"
)

// LocalSource is a user-provided RPSL input file.
type LocalSource struct {
	RIR  string
	Path string
}

// Options configures a compile run.
type Options struct {
	OutputDir      string
	WorkDir        string
	SkipDownload   bool
	IncludeRIPE    bool
	IncludeAPNIC   bool
	IncludeAFRINIC bool
	// RequireAFRINIC делает недоступность AFRINIC фатальной. По умолчанию нет:
	// ftp.afrinic.net не отвечает с раннеров GitHub (TLS handshake timeout),
	// и раньше это валило весь ночной билд, хотя остальные RIR были на месте.
	RequireAFRINIC bool
	ARINXMLPath    string
	LACNICDBPath   string
	LocalSources   []LocalSource
}

// Compile builds SQLite, DuckDB, Parquet, and CSV outputs from public or local RPSL sources.
func Compile(ctx context.Context, opts Options, log io.Writer) error {
	opts = opts.withDefaults()
	if err := os.MkdirAll(opts.OutputDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(opts.WorkDir, 0o755); err != nil {
		return err
	}

	sourceList, skipped, err := prepareSources(ctx, opts, log)
	if err != nil {
		return err
	}
	sqlitePath := filepath.Join(opts.OutputDir, "net_owner_directory.sqlite")
	csvPath := filepath.Join(opts.OutputDir, "net_owner_directory.csv")
	duckdbPath := filepath.Join(opts.OutputDir, "net_owner_directory.duckdb")
	parquetPath := filepath.Join(opts.OutputDir, "net_owner_directory.parquet")
	statsJSONPath := filepath.Join(opts.OutputDir, "net_owner_directory.stats.json")
	statsMarkdownPath := filepath.Join(opts.OutputDir, "net_owner_directory.stats.md")
	_ = os.Remove(sqlitePath)

	store, err := db.Open(sqlitePath)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.Init(ctx); err != nil {
		return err
	}

	if err := ingestSources(ctx, store, sourceList, log); err != nil {
		return err
	}
	fmt.Fprintln(log, "building flat join table")
	if err := store.Flatten(ctx); err != nil {
		return err
	}
	fmt.Fprintln(log, "exporting CSV")
	if err := store.ExportCSV(ctx, csvPath); err != nil {
		return err
	}
	fmt.Fprintln(log, "writing dataset saturation stats")
	stats, err := store.ExportStats(ctx, statsJSONPath, statsMarkdownPath)
	if err != nil {
		return err
	}
	fmt.Fprintln(log, "loading flat rows for DuckDB and Parquet export")
	flatRows, err := store.FlatRows(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "exporting DuckDB rows=%d\n", len(flatRows))
	if err := artifacts.ExportDuckDB(ctx, duckdbPath, flatRows); err != nil {
		return err
	}
	fmt.Fprintf(log, "exporting Parquet rows=%d\n", len(flatRows))
	if err := artifacts.ExportParquet(parquetPath, flatRows); err != nil {
		return err
	}
	fmt.Fprintf(log, "wrote %s\n", sqlitePath)
	fmt.Fprintf(log, "wrote %s\n", csvPath)
	fmt.Fprintf(log, "wrote %s\n", duckdbPath)
	fmt.Fprintf(log, "wrote %s\n", parquetPath)
	fmt.Fprintf(log, "wrote %s\n", statsJSONPath)
	if len(skipped) > 0 {
		// пропуск обязан доехать до release notes, иначе неполный датасет выглядит полным
		note := fmt.Sprintf("\n## Skipped sources\n\nDataset built without %s: the RIR host did not answer from this runner "+
			"(see build log). Re-run with `-require-afrinic` to make it fatal.\n", strings.Join(skipped, ", "))
		if f, err := os.OpenFile(statsMarkdownPath, os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString(note)
			_ = f.Close()
		}
		fmt.Fprintf(log, "WARNING: датасет без %s (записано в %s)\n", strings.Join(skipped, ", "), statsMarkdownPath)
	}
	fmt.Fprintf(log, "wrote %s\n", statsMarkdownPath)
	fmt.Fprintf(log, "coverage: %.2f%% rows with contact email (%d/%d)\n", stats.EmailCoveragePct, stats.NetworksWithEmail, stats.TotalNetworks)
	return nil
}

func (o Options) withDefaults() Options {
	if o.OutputDir == "" {
		o.OutputDir = "dist"
	}
	if o.WorkDir == "" {
		o.WorkDir = "tmp/rir-sql-forge"
	}
	return o
}

func prepareSources(ctx context.Context, opts Options, log io.Writer) ([]sources.Source, []string, error) {
	var sourceList []sources.Source
	for _, local := range opts.LocalSources {
		if local.Path == "" {
			continue
		}
		rir := strings.ToUpper(strings.TrimSpace(local.RIR))
		if rir == "" {
			rir = "LOCAL"
		}
		sourceList = append(sourceList, sources.Source{RIR: rir, LocalPath: local.Path, Gzip: strings.HasSuffix(local.Path, ".gz"), UserProvided: true})
	}

	if opts.LACNICDBPath == "" {
		fmt.Fprintln(log, "LACNIC bulk path not provided; skipping LACNIC")
	} else {
		sourceList = append(sourceList, sources.Source{RIR: "LACNIC", LocalPath: opts.LACNICDBPath, Gzip: strings.HasSuffix(opts.LACNICDBPath, ".gz"), UserProvided: true})
	}
	if opts.ARINXMLPath == "" {
		fmt.Fprintln(log, "ARIN XML path not provided; skipping ARIN")
	} else {
		fmt.Fprintf(log, "ARIN XML parsing is not implemented for %s; skipping ARIN without failing public compilation\n", opts.ARINXMLPath)
	}

	if opts.SkipDownload {
		fmt.Fprintln(log, "public downloads skipped")
		return sourceList, nil, nil
	}

	client := downloader.Client{}
	var skipped []string
	for _, src := range sources.Public(opts.IncludeRIPE, opts.IncludeAPNIC, opts.IncludeAFRINIC) {
		fmt.Fprintf(log, "downloading %s %s from %s\n", src.RIR, src.ObjectHint, src.URL)
		downloaded, err := client.Download(ctx, opts.WorkDir, src)
		if err != nil {
			if tolerableMissing(src.RIR, opts) {
				fmt.Fprintf(log, "WARNING: %s недоступен, собираю без него: %v\n", src.RIR, err)
				skipped = append(skipped, src.RIR)
				continue
			}
			return nil, nil, err
		}
		fmt.Fprintf(log, "downloaded %s %s to %s\n", downloaded.RIR, downloaded.ObjectHint, downloaded.LocalPath)
		sourceList = append(sourceList, downloaded)
	}
	return sourceList, skipped, nil
}

// tolerableMissing отвечает, можно ли собрать датасет без этого RIR. Пропуск
// допускается только для AFRINIC и только когда не выставлен -require-afrinic:
// их ftp-хост закрыт для раннеров GitHub, и билд не должен падать из-за этого,
// но пропуск обязан быть виден в отчёте.
func tolerableMissing(rir string, opts Options) bool {
	if opts.RequireAFRINIC {
		return false
	}
	return strings.EqualFold(rir, "AFRINIC")
}

func ingestSources(ctx context.Context, store *db.Store, sourceList []sources.Source, log io.Writer) error {
	var networks []parser.Network
	orgs := map[string]parser.Organisation{}
	contacts := map[string]parser.Contact{}

	for _, src := range sourceList {
		started := time.Now()
		fmt.Fprintf(log, "parsing %s %s from %s\n", src.RIR, sourceLabel(src), src.LocalPath)
		records, err := parseSource(ctx, src)
		if err != nil {
			return fmt.Errorf("%s %s: %w", src.RIR, src.LocalPath, err)
		}
		var sourceNetworks, sourceOrgs, sourceContacts int
		for _, record := range records {
			networks = append(networks, record.Networks...)
			sourceNetworks += len(record.Networks)
			if record.Organisation != nil && record.Organisation.OrgID != "" {
				orgs[record.Organisation.OrgID] = *record.Organisation
				sourceOrgs++
			}
			if record.Contact != nil && record.Contact.ContactID != "" {
				contacts[record.Contact.ContactID] = *record.Contact
				sourceContacts++
			}
		}
		fmt.Fprintf(log, "parsed %s %s: records=%d networks=%d organisations=%d contacts=%d elapsed=%s\n",
			src.RIR, sourceLabel(src), len(records), sourceNetworks, sourceOrgs, sourceContacts, time.Since(started).Round(time.Second))
	}

	orgRows := make([]parser.Organisation, 0, len(orgs))
	for _, org := range orgs {
		orgRows = append(orgRows, org)
	}
	contactRows := make([]parser.Contact, 0, len(contacts))
	for _, contact := range contacts {
		contactRows = append(contactRows, contact)
	}
	fmt.Fprintf(log, "inserting networks rows=%d batch_size=50000\n", len(networks))
	if err := store.InsertNetworks(ctx, networks, 50000); err != nil {
		return err
	}
	fmt.Fprintf(log, "upserting organisations rows=%d\n", len(orgRows))
	if err := store.UpsertOrganisations(ctx, orgRows); err != nil {
		return err
	}
	fmt.Fprintf(log, "upserting contacts rows=%d\n", len(contactRows))
	return store.UpsertContacts(ctx, contactRows)
}

func sourceLabel(src sources.Source) string {
	if src.ObjectHint != "" {
		return src.ObjectHint
	}
	if src.UserProvided {
		return "local"
	}
	return "source"
}

func parseSource(ctx context.Context, src sources.Source) ([]parser.Record, error) {
	file, err := os.Open(src.LocalPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var reader io.Reader = file
	if src.Gzip || strings.HasSuffix(src.LocalPath, ".gz") {
		gz, err := gzip.NewReader(file)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = gz
	}
	return parser.ParseAll(ctx, reader, src.RIR)
}
