package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/hzc19970630/rag-platform/contracts/httpapi"
	"github.com/hzc19970630/rag-platform/internal/apperror"
	"github.com/hzc19970630/rag-platform/internal/identity"
	"github.com/hzc19970630/rag-platform/internal/transport/views"
)

type DepartmentDeps struct {
	Identity *identity.Service
}

func RegisterDepartmentRoutes(protected *gin.RouterGroup, deps DepartmentDeps) {
	depts := protected.Group("/departments")

	depts.GET("", func(c *gin.Context) {
		if deps.Identity == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		rows, err := deps.Identity.ListDepartments(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DepartmentList(rows))
	})

	depts.POST("", func(c *gin.Context) {
		if deps.Identity == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		var req httpapi.DepartmentCreateRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeError(c, err)
			return
		}
		row, err := deps.Identity.CreateDepartment(c.Request.Context(), accessContext(c).Principal, identity.DepartmentCreateInput{
			Name:             req.Name,
			ParentID:         req.ParentID,
			ExternalGroupKey: req.ExternalGroupKey,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusCreated, views.Department(row))
	})

	depts.PATCH("/:id", func(c *gin.Context) {
		if deps.Identity == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		raw, err := c.GetRawData()
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				writeError(c, err)
				return
			}
			writeError(c, apperror.Invalidf("read request body: %w", err))
			return
		}
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(raw, &rawMap); err != nil || rawMap == nil {
			writeError(c, apperror.Invalidf("request body must be a JSON object"))
			return
		}
		var req httpapi.DepartmentUpdateRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			writeError(c, err)
			return
		}
		_, parentSet := rawMap["parentId"]
		row, err := deps.Identity.UpdateDepartment(c.Request.Context(), accessContext(c).Principal, c.Param("id"), identity.DepartmentUpdateInput{
			Name:             req.Name,
			ParentID:         req.ParentID,
			ParentIDSet:      parentSet,
			ExternalGroupKey: req.ExternalGroupKey,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.Department(row))
	})

	depts.DELETE("/:id", func(c *gin.Context) {
		if deps.Identity == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if err := deps.Identity.DeleteDepartment(c.Request.Context(), accessContext(c).Principal, c.Param("id")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	depts.GET("/:id/members", func(c *gin.Context) {
		if deps.Identity == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		rows, err := deps.Identity.ListDepartmentMembers(c.Request.Context(), accessContext(c).Principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DepartmentMemberList(rows))
	})

	depts.POST("/:id/members", func(c *gin.Context) {
		if deps.Identity == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		var req httpapi.DepartmentMembersAddRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			writeError(c, err)
			return
		}
		rows, err := deps.Identity.AddDepartmentMembers(c.Request.Context(), accessContext(c).Principal, c.Param("id"), req.UserIDs)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.DepartmentMemberList(rows))
	})

	depts.DELETE("/:id/members/:userID", func(c *gin.Context) {
		if deps.Identity == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		if err := deps.Identity.RemoveDepartmentMember(c.Request.Context(), accessContext(c).Principal, c.Param("id"), c.Param("userID")); err != nil {
			writeError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	})

	protected.GET("/identity/groups", func(c *gin.Context) {
		if deps.Identity == nil {
			writeError(c, apperror.ErrNotFound)
			return
		}
		rows, err := deps.Identity.ListIdentityGroups(c.Request.Context(), accessContext(c).Principal)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, views.IdentityGroupList(rows))
	})
}
