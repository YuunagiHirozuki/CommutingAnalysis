// Package web 内嵌前端构建产物(backend/web/dist),供后端单进程提供页面。
package web

import "embed"

//go:embed dist
var Dist embed.FS
