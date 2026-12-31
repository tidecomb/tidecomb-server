package cli

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/config"
	"github.com/tidecomb/tidecomb-server/internal/db"
)

var libraryCmd = &cobra.Command{
	Use:   "library",
	Short: "Manage media libraries: list, add, edit, remove",
}

var libraryListOutput string

var libraryListCmd = &cobra.Command{
	Use:   "list",
	Short: "List configured libraries and their mount status",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		format, err := parseFormat(libraryListOutput)
		if err != nil {
			return err
		}
		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()
		libs, err := store.ListLibraries(cmd.Context())
		if err != nil {
			return err
		}

		type libraryStatus struct {
			config.Library
			Status string `json:"status"`
		}
		statuses := make([]libraryStatus, 0, len(libs))
		rows := make([][]string, 0, len(libs))
		for _, lib := range libs {
			status := "mounted"
			if info, err := os.Stat(lib.Path); err != nil || !info.IsDir() {
				status = "missing"
			}
			statuses = append(statuses, libraryStatus{Library: lib, Status: status})
			rows = append(rows, []string{
				lib.ID, lib.Name, string(lib.Type), status, lib.Path,
			})
		}
		headers := []string{"ID", "NAME", "TYPE", "STATUS", "PATH"}
		return printResult(cmd.OutOrStdout(), format, headers, rows, statuses)
	},
}

var (
	libAddID          string
	libAddName        string
	libAddPath        string
	libAddType        string
	libAddStructure   string
	libAddPlacement   string
	libAddInboxPath   string
	libAddConvertQual string
)

var libraryAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add a media library",
	Long: "Add a media library to the database. The path must exist. If --id is " +
		"omitted it is derived from --name (lowercased, non-alphanumerics to '-').",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		id := libAddID
		if id == "" {
			id = slugifyID(libAddName)
		}
		lib := config.Library{
			ID:              id,
			Name:            libAddName,
			Path:            libAddPath,
			Type:            config.MediaType(libAddType),
			Structure:       libAddStructure,
			UploadPlacement: libAddPlacement,
			InboxPath:       libAddInboxPath,
			ConvertQuality:  libAddConvertQual,
			// On by default, matching the dashboard's create form; the
			// resolver forces it off for photo/audio regardless.
			HoverPreview: true,
			// Also on by default. 0 is a real offset, so it is set here.
			ChapterThumbnails:      true,
			ChapterThumbnailOffset: config.DefaultChapterThumbnailOffset,
		}
		if err := config.ValidateLibrary(&lib); err != nil {
			return err
		}
		if err := config.CheckPathExists(lib.Path); err != nil {
			return err
		}
		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()
		if err := store.CreateLibrary(cmd.Context(), &lib); err != nil {
			if db.IsUniqueViolation(err) {
				return fmt.Errorf("a library with id %q already exists", lib.ID)
			}
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "added library %q (%s) at %s\n", lib.ID, lib.Type, lib.Path)
		return nil
	},
}

var (
	libEditName        string
	libEditPath        string
	libEditType        string
	libEditStructure   string
	libEditPlacement   string
	libEditInboxPath   string
	libEditConvertQual string
)

var libraryEditCmd = &cobra.Command{
	Use:   "edit <id>",
	Short: "Edit a media library",
	Long:  "Update fields of an existing library. Only the flags you pass are changed.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()
		ctx := cmd.Context()
		lib, err := store.GetLibrary(ctx, args[0])
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("no library with id %q", args[0])
			}
			return err
		}
		f := cmd.Flags()
		if f.Changed("name") {
			lib.Name = libEditName
		}
		if f.Changed("path") {
			lib.Path = libEditPath
		}
		if f.Changed("type") {
			lib.Type = config.MediaType(libEditType)
		}
		if f.Changed("structure") {
			lib.Structure = libEditStructure
		}
		if f.Changed("upload-placement") {
			lib.UploadPlacement = libEditPlacement
		}
		if f.Changed("inbox-path") {
			lib.InboxPath = libEditInboxPath
		}
		if f.Changed("convert-quality") {
			lib.ConvertQuality = libEditConvertQual
		}
		if err := config.ValidateLibrary(lib); err != nil {
			return err
		}
		if err := config.CheckPathExists(lib.Path); err != nil {
			return err
		}
		if err := store.SaveLibrary(ctx, lib); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "updated library %q\n", lib.ID)
		return nil
	},
}

var libraryRemoveCmd = &cobra.Command{
	Use:     "remove <id>",
	Aliases: []string{"rm"},
	Short:   "Remove a media library and its indexed files",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()
		ctx := cmd.Context()
		if _, err := store.GetLibrary(ctx, args[0]); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("no library with id %q", args[0])
			}
			return err
		}
		if err := store.DeleteLibrary(ctx, args[0]); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "removed library %q\n", args[0])
		return nil
	},
}

var slugTrimRe = regexp.MustCompile(`^[^a-z0-9]+|[^a-z0-9]+$`)
var slugCollapseRe = regexp.MustCompile(`[^a-z0-9]+`)

// slugifyID derives a database-friendly id from a display name: lowercase,
// runs of non-alphanumerics collapsed to '-', edges trimmed.
func slugifyID(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = slugTrimRe.ReplaceAllString(s, "")
	s = slugCollapseRe.ReplaceAllString(s, "-")
	if len(s) > config.MaxIDLen {
		s = strings.Trim(s[:config.MaxIDLen], "-_")
	}
	return s
}

func init() {
	libraryListCmd.Flags().StringVarP(&libraryListOutput, "output", "o",
		string(FormatTabular), "output format: tabular, json, or yaml")

	libraryAddCmd.Flags().StringVar(&libAddID, "id", "", "library id (derived from --name if omitted)")
	libraryAddCmd.Flags().StringVar(&libAddName, "name", "", "display name")
	libraryAddCmd.Flags().StringVar(&libAddPath, "path", "", "absolute base path (must exist)")
	libraryAddCmd.Flags().StringVar(&libAddType, "type", "", "library type: video, photo, audio, or mixed")
	libraryAddCmd.Flags().StringVar(&libAddStructure, "structure", "", "destination-path template for new files (optional)")
	libraryAddCmd.Flags().StringVar(&libAddPlacement, "upload-placement", "", "where an upload lands: structure (render the template, inbox as fallback) or inbox (always); empty means structure")
	libraryAddCmd.Flags().StringVar(&libAddInboxPath, "inbox-path", "", "directory uploads fall back to when their metadata cannot fill the template (default Inbox)")
	libraryAddCmd.Flags().StringVar(&libAddConvertQual, "convert-quality", "", "audio re-encode preset used by tidecomb convert: low, medium or high (video and audio libraries; only applies to audio that must be re-encoded)")

	libraryEditCmd.Flags().StringVar(&libEditName, "name", "", "display name")
	libraryEditCmd.Flags().StringVar(&libEditPath, "path", "", "absolute base path (must exist)")
	libraryEditCmd.Flags().StringVar(&libEditType, "type", "", "library type: video, photo, audio, or mixed")
	libraryEditCmd.Flags().StringVar(&libEditStructure, "structure", "", "destination-path template for new files")
	libraryEditCmd.Flags().StringVar(&libEditPlacement, "upload-placement", "", "where an upload lands: structure (render the template, inbox as fallback) or inbox (always)")
	libraryEditCmd.Flags().StringVar(&libEditInboxPath, "inbox-path", "", "directory uploads fall back to when their metadata cannot fill the template (default Inbox)")
	libraryEditCmd.Flags().StringVar(&libEditConvertQual, "convert-quality", "", "audio re-encode preset used by tidecomb convert: low, medium or high (video and audio libraries; only applies to audio that must be re-encoded)")

	libraryCmd.AddCommand(libraryListCmd, libraryAddCmd, libraryEditCmd, libraryRemoveCmd)
}
