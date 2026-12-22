package repository

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The old repository constructors return (nil, nil) when a row is absent.
// Keep that convention at the compatibility boundary only.
func optional[T any](row *T, err error) (*T, error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return row, err
}

// GetOneByUniqueColumn 根据唯一列查询一条记录
func GetOneByUniqueColumn[T any](ctx context.Context, db *gorm.DB, column string, value any) (*T, error) {
	result, err := gorm.G[T](db).
		Where("? = ?", clause.Column{Name: column}, value).
		First(ctx)

	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &result, nil
}

// DeleteByUniqueColumn 根据唯一列删除记录
func DeleteByUniqueColumn[T any](ctx context.Context, db *gorm.DB, column string, value any) (int, error) {
	rowsAffected, err := gorm.G[T](db).
		Where("? = ?", clause.Column{Name: column}, value).
		Delete(ctx)
	return rowsAffected, err
}

// FindByColumn 查找符合单列条件的记录（返回多条）
func FindByColumn[T any](ctx context.Context, db *gorm.DB, column string, value any) ([]T, error) {
	results, err := gorm.G[T](db).
		Where("? = ?", clause.Column{Name: column}, value).
		Find(ctx)
	if err != nil {
		return nil, err
	}
	return results, nil
}

// CountWhere 在给定条件下计数，query 是 SQL 条件字符串（例如 "license_id = ? AND status = ?")
func CountWhere(ctx context.Context, db *gorm.DB, model any, query string, args ...any) (int64, error) {
	var cnt int64
	err := db.WithContext(ctx).
		Model(model).
		Where(query, args...).
		Count(&cnt).Error
	if err != nil {
		return 0, err
	}
	return cnt, nil
}

// UpdateByColumn 通用按列更新记录的函数，updates 可以是 struct 或 map[string]interface{}
func UpdateByColumn[T any](ctx context.Context, db *gorm.DB, column string, value any, updates any) (int, error) {
	result := db.WithContext(ctx).
		Model(new(T)).
		Where("? = ?", clause.Column{Name: column}, value).
		Updates(updates)
	if result.Error != nil {
		return 0, result.Error
	}
	return int(result.RowsAffected), nil
}
