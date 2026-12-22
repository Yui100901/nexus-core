package global

import (
	"os"
	"testing"
)

func TestReadConfigDoesNotReplaceLegacySettings(t *testing.T) {
	t.Chdir(t.TempDir())
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile("config-dev.yml", []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	previous := defaults.cfg
	t.Cleanup(func() { defaults.cfg = previous })
	defaults.cfg = nil
	write("port: 8011\n")
	legacy := GetConfig()
	write("port: 8012\n")
	dev := ReadDevelopmentConfig()
	dev.DBConfig.ConnectList[0].Name = "dev2"
	write("port: 8013\ndb_list:\n  default_db_name: prod\n  connect_list:\n    - name: prod\n      db_type: sqlite\n      db_path: /test.db\n")
	prod, err := ReadProductionConfig()
	if err != nil {
		t.Fatal(err)
	}
	if GetConfig() != legacy || legacy.Port != 8011 || legacy.DBConfig.ConnectList[0].Name != "test" || dev.Port != 8012 || prod.Port != 8013 {
		t.Fatal("process defaults or independent application settings overwritten")
	}
}
