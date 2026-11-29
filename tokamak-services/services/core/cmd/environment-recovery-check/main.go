package main

import (
	"fmt"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"os"
	"tokamak/core/internal/infra/database"
)

func main() {
	dsn := os.Getenv("CONFIGURATION_TEST_DATABASE_URL")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "isolated test database required")
		os.Exit(1)
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "could not open test database")
		os.Exit(1)
	}
	if err := database.AutoMigrate(db, "llm_api"); err != nil {
		fmt.Fprintln(os.Stderr, "recovery migration check failed")
		os.Exit(1)
	}
	var value string
	if err := db.Raw("SELECT value FROM llm_api.environment_recovery_probe").Scan(&value).Error; err != nil || value != "preserved" {
		fmt.Fprintln(os.Stderr, "recovery data check failed")
		os.Exit(1)
	}
	fmt.Println("Previous migration runner accepts the upgraded database; existing data is preserved.")
}
