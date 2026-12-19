package global

import (
	"fmt"
	"log"
	"os"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

//
// @Author yfy2001
// @Date 2026/3/26 09 21
//

var (
	DB *gorm.DB
)

func GetLogger(sc *gin.Context) *log.Logger {
	traceID := logCorrelationID(sc.GetHeader("X-Trace-ID"))
	requestID := logCorrelationID(sc.GetHeader("X-Request-ID"))
	method := sc.Request.Method
	path := sc.FullPath()
	prefix := fmt.Sprintf("[TraceID:%s] [RequestID:%s] [%s %s] ", traceID, requestID, method, path)
	logger := log.New(os.Stdout, prefix, log.LstdFlags)
	return logger
}

// Only accept canonical correlation IDs. A 32-character license key also
// parses as a UUID, but must never be copied into the logger prefix.
func logCorrelationID(raw string) string {
	if id, err := uuid.Parse(raw); err == nil && id.String() == raw {
		return raw
	}
	return uuid.NewString()
}
