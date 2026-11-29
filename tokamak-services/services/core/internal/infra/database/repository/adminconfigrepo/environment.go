package adminconfigrepo

import (
	"context"
	"encoding/json"
	"gorm.io/gorm/clause"
	"time"
	"tokamak/contract/configenv"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/adminconfig"
)

type environmentRecord struct {
	Environment string `gorm:"primaryKey"`
	Service     string `gorm:"primaryKey"`
	Pod         string `gorm:"primaryKey"`
	Payload     string `gorm:"type:jsonb"`
	ObservedAt  time.Time
}

func (environmentRecord) TableName() string { return "environment_reports" }
func (repository *GormRepository) SaveEnvironmentReport(ctx context.Context, report configenv.Report) error {
	raw, err := json.Marshal(report)
	if err != nil {
		return environmentError(ctx, err)
	}
	record := environmentRecord{Environment: report.Environment, Service: report.Service, Pod: report.Pod,
		Payload: string(raw), ObservedAt: time.Now().UTC()}
	err = repository.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "environment"}, {Name: "service"}, {Name: "pod"}},
		DoUpdates: clause.AssignmentColumns([]string{"payload", "observed_at"}),
	}).Create(&record).Error
	if err != nil {
		return environmentError(ctx, err)
	}
	err = repository.db.WithContext(ctx).Where("observed_at < ?", time.Now().Add(-24*time.Hour)).Delete(&environmentRecord{}).Error
	if err != nil {
		return environmentError(ctx, err)
	}
	return nil
}
func (repository *GormRepository) ListEnvironmentReports(ctx context.Context, band string) ([]adminconfig.ObservedReport, error) {
	var records []environmentRecord
	err := repository.db.WithContext(ctx).Where("environment = ? AND observed_at > ?", band, time.Now().Add(-24*time.Hour)).
		Order("service, observed_at DESC").Limit(1000).Find(&records).Error
	if err != nil {
		return nil, environmentError(ctx, err)
	}
	reports := make([]adminconfig.ObservedReport, 0, len(records))
	for _, record := range records {
		var report configenv.Report
		if err := json.Unmarshal([]byte(record.Payload), &report); err != nil {
			continue
		}
		reports = append(reports, adminconfig.ObservedReport{Report: report, ObservedAt: record.ObservedAt})
	}
	return reports, nil
}
func environmentError(ctx context.Context, err error) error {
	return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError,
		"environment report storage unavailable", err, "bd7ba017-4a29-445e-bcf4-36ec9d1f9d40")
}
