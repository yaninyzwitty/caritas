package loan

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	loanv1 "github.com/yaninyzwitty/caritas-backend/gen/loan/v1"
	"github.com/yaninyzwitty/caritas-backend/internal/auth"
	loansqlc "github.com/yaninyzwitty/caritas-backend/internal/loan/repository/sqlc"
	"github.com/yaninyzwitty/caritas-backend/internal/share"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type Handlers struct {
	loanv1.UnimplementedLoanServiceServer
	loanv1.UnimplementedRepaymentServiceServer
	loanv1.UnimplementedCreditServiceServer
	store   *Store
	service *Service
}

func NewHandlers(store *Store, service *Service) *Handlers {
	return &Handlers{
		store:   store,
		service: service,
	}
}

// requireLoanBranch checks ID-based loan operations; without it, a known loan ID could bypass branch-scoped listings.
func (h *Handlers) requireLoanBranch(ctx context.Context, loanID pgtype.UUID) error {
	actor, _ := auth.PrincipalFromContext(ctx)
	loan, err := h.service.GetLoan(ctx, loanID)
	if err != nil {
		return mapServiceError(err)
	}
	if !auth.CanAccessBranch(actor, loan.BranchID) {
		return status.Error(codes.NotFound, "loan not found")
	}
	return nil
}

const defaultBranchID = 1

// mapServiceError keeps loan RPCs on stable gRPC codes while preserving service
// sentinel errors for Go callers. Without it, expected domain failures are sent
// to clients as Internal/Unknown and cannot be handled safely.
func mapServiceError(err error) error {
	switch {
	case errors.Is(err, ErrRepaymentAmountConflict):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, ErrLoanNotFound), errors.Is(err, ErrGuarantorNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, pgx.ErrNoRows):
		return status.Error(codes.NotFound, "not found")
	case errors.Is(err, ErrInvalidLoanAmount), errors.Is(err, ErrInvalidInterestRate), errors.Is(err, ErrInvalidRepaymentPeriod),
		errors.Is(err, ErrInvalidGuaranteedAmount), errors.Is(err, ErrGatewayTransactionID), errors.Is(err, ErrDuplicateGuarantor):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, ErrInvalidStatusTransition), errors.Is(err, ErrInvalidGuarantorStatus), errors.Is(err, ErrSelfGuarantee),
		errors.Is(err, share.ErrGuaranteeCapacity), errors.Is(err, share.ErrLoanSecurity),
		errors.Is(err, share.ErrAccountNotFound), errors.Is(err, share.ErrAccountNotActive),
		errors.Is(err, ErrTooManyGuarantors), errors.Is(err, ErrInsufficientCollateral),
		errors.Is(err, ErrPaymentNotAllowed), errors.Is(err, ErrRepaymentScheduleMissing), errors.Is(err, ErrMemberNotActive),
		errors.Is(err, ErrGuarantorNotActive):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	default:
		return status.Error(codes.Internal, "internal server error")
	}
}

func (h *Handlers) ApplyForLoan(ctx context.Context, req *loanv1.ApplyForLoanRequest) (*loanv1.ApplyForLoanResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request must never be nil")
	}

	if req.GetBranchId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "branch id is invalid")

	}

	if req.GetMemberId() == "" {
		return nil, status.Error(codes.InvalidArgument, "member id is required")

	}

	interestRate := req.GetInterestRate()

	if interestRate == "" {
		interestRate = "0.01" // equitable to 0.01 of previous loan balance
	}

	interestAmountInPercentage, err := parseNumeric(interestRate)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "interest rate must be a valid numeric value")
	}

	if len(req.GetGuarantors()) > 20 {
		return nil, status.Error(codes.InvalidArgument, "guarantors cannot contain more than 20 guarantors")
	}

	memberID, err := stringToUUID(req.GetMemberId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid member_id")
	}

	branchID := int64(req.GetBranchId())

	principalAmount, err := parseNumeric(req.GetPrincipal())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "principal must be a valid numeric value")
	}

	actor, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authenticated admin is required")
	}
	if !auth.CanAccessBranch(actor, branchID) {
		return nil, status.Error(codes.PermissionDenied, "Your staff account cannot access this branch.")
	}

	guarantors := make([]ProposedGuarantor, 0, len(req.GetGuarantors()))
	for _, guarantor := range req.GetGuarantors() {
		id, err := stringToUUID(guarantor.GetGuarantorId())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid guarantor_id")
		}
		guaranteedAmount, err := parseNumeric(guarantor.GetGuaranteedAmount())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "guaranteed_amount must be a valid numeric value")
		}
		guarantors = append(guarantors, ProposedGuarantor{
			GuarantorID:      id,
			GuaranteedAmount: guaranteedAmount,
		})
	}

	sharePledge := pgtype.Numeric{Int: new(big.Int), Exp: -9, Valid: true}
	if amount := req.GetApplicantSharePledgeAmount(); amount != nil {
		sharePledge.Int.SetInt64(amount.GetUnits())
		sharePledge.Int.Mul(sharePledge.Int, big.NewInt(1_000_000_000))
		sharePledge.Int.Add(sharePledge.Int, big.NewInt(int64(amount.GetNanos())))
	}

	loan, err := h.service.ApplyForLoan(ctx, loansqlc.CreateLoanParams{
		MemberID:              memberID,
		BranchID:              branchID,
		Principal:             principalAmount,
		InterestRate:          interestAmountInPercentage,
		RepaymentPeriodMonths: req.GetRepaymentPeriodMonths(),
		UpdatedBy:             actor.ID,
	}, sharePledge, guarantors)

	if err != nil {
		return nil, mapServiceError(err)
	}

	return &loanv1.ApplyForLoanResponse{
		LoanId: loan.ID.String(),
		Status: loanStatusToProto(loan.Status),
	}, nil

}

func (h *Handlers) ApproveLoan(ctx context.Context, req *loanv1.ApproveLoanRequest) (*loanv1.ApproveLoanResponse, error) {
	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}

	if req.GetReason() == "" {
		return nil, status.Error(codes.InvalidArgument, "reason for the loan approval is required")
	}
	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	actor, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authenticated admin is required")
	}

	reason := req.GetReason()

	loanApproval, err := h.service.ApproveLoan(ctx, loanID, actor.ID, reason)
	if err != nil {
		return nil, mapServiceError(err)
	}

	return &loanv1.ApproveLoanResponse{
		NewStatus:  loanStatusToProto(loanApproval.Status),
		ApprovedAt: timestamppb.New(loanApproval.UpdatedAt.Time),
	}, nil

}

func (h *Handlers) RejectLoan(ctx context.Context, req *loanv1.RejectLoanRequest) (*loanv1.RejectLoanResponse, error) {
	if req.LoanId == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}

	if req.Reason == "" {
		return nil, status.Error(codes.InvalidArgument, "exact reason is required")
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	actor, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authenticated admin is required")
	}

	loanRejection, err := h.service.RejectLoan(ctx, loanID, actor.ID, req.Reason)
	if err != nil {
		return nil, mapServiceError(err)
	}

	return &loanv1.RejectLoanResponse{
		NewStatus:  loanStatusToProto(loanRejection.Status),
		RejectedAt: timestamppb.New(loanRejection.UpdatedAt.Time),
	}, nil
}

// TODO-possibly at the end implement disburseloan (CODEX DONT READ THIS; THIS IS FOR THE NEAR FUTURE)
func (h *Handlers) DisburseLoan(ctx context.Context, req *loanv1.DisburseLoanRequest) (*loanv1.DisburseLoanResponse, error) {
	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loanId is required")
	}

	if req.Reason == "" {
		return nil, status.Error(codes.InvalidArgument, "the exact reason is required")
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	actor, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authenticated admin is required")
	}

	transaction, loanDisbursed, err := h.service.DisburseLoan(ctx, loanID, actor.ID, req.GetReason())

	if err != nil {
		return nil, mapServiceError(err)

	}

	return &loanv1.DisburseLoanResponse{
		NewStatus:   loanStatusToProto(loanDisbursed.Status),
		DisbursedAt: timestamppb.New(loanDisbursed.UpdatedAt.Time),
		ReferenceId: transaction.ReferenceID.String(),
	}, nil

}
func (h *Handlers) GetLoan(ctx context.Context, req *loanv1.GetLoanRequest) (*loanv1.GetLoanResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}

	var (
		loan loansqlc.GetLoanByIDRow
		err  error
	)

	switch target := req.GetLoanStatusParam().(type) {
	case *loanv1.GetLoanRequest_LoanId:
		loanID, parseErr := stringToUUID(target.LoanId)
		if parseErr != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
		}

		loan, err = h.service.GetLoan(ctx, loanID)

	case *loanv1.GetLoanRequest_MemberId:
		memberID, parseErr := stringToUUID(target.MemberId)
		if parseErr != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid member_id")
		}

		memberLoan, getErr := h.service.GetLoanByMemberID(ctx, memberID)
		loan, err = loansqlc.GetLoanByIDRow(memberLoan), getErr

	default:
		return nil, status.Error(
			codes.InvalidArgument,
			"either loan_id or member_id is required",
		)

	}

	if err != nil {
		return nil, mapServiceError(err)
	}
	actor, _ := auth.PrincipalFromContext(ctx)
	if !auth.CanAccessBranch(actor, loan.BranchID) {
		return nil, status.Error(codes.NotFound, "loan not found")
	}

	security, err := h.store.GetLoanSecuritySummary(ctx, loan.ID)
	if err != nil {
		return nil, status.Error(codes.Internal, "could not read loan security")
	}
	financial, err := h.store.GetLoanFinancialSummary(ctx, loan.ID)
	if err != nil {
		return nil, status.Error(codes.Internal, "could not read loan balances")
	}
	// Read status alongside its balances so a concurrent repayment cannot show stale Active with settled debt.
	loan.Status, loan.PreviousStatus, loan.UpdatedAt = financial.Status, financial.PreviousStatus, financial.UpdatedAt
	outstandingPrincipal := numericToString(financial.PrincipalOutstanding)
	var disbursedAt *timestamppb.Timestamp
	if loan.DisbursedAt.Valid {
		disbursedAt = timestamppb.New(loan.DisbursedAt.Time)
	}
	shortfall := numericToScale(loan.Principal, -4)
	shortfall.Sub(shortfall, numericToScale(security.ApplicantPledge, -4))
	shortfall.Sub(shortfall, numericToScale(security.ApprovedGuarantees, -4))
	if shortfall.Sign() < 0 {
		shortfall.SetInt64(0)
	}
	return &loanv1.GetLoanResponse{
		Loan: &loanv1.Loan{
			Id:                        loan.ID.String(),
			MemberId:                  loan.MemberID.String(),
			BranchId:                  strconv.FormatInt(loan.BranchID, 10),
			Principal:                 numericToString(loan.Principal),
			InterestRate:              numericToString(loan.InterestRate),
			RepaymentPeriodMonths:     loan.RepaymentPeriodMonths,
			Status:                    loanStatusToProto(loan.Status),
			DisbursedAt:               disbursedAt,
			CreatedAt:                 timestamppb.New(loan.CreatedAt.Time),
			UpdatedAt:                 timestamppb.New(loan.UpdatedAt.Time),
			UpdatedBy:                 loan.UpdatedBy.String(),
			PreviousStatus:            string(loan.PreviousStatus.LoanStatus),
			ApplicantSharePledge:      numericToString(security.ApplicantPledge),
			ApprovedGuarantorCoverage: numericToString(security.ApprovedGuarantees),
			CollateralShortfall:       numericToString(pgtype.Numeric{Int: shortfall, Exp: -4, Valid: true}),
			OutstandingPrincipal:      &outstandingPrincipal,
			FinancialSummary: &loanv1.LoanFinancialSummary{
				PrincipalOutstanding:        numericToString(financial.PrincipalOutstanding),
				AssessedInterestOutstanding: numericToString(financial.AssessedInterestOutstanding),
				UnpostedInterest:            numericToString(financial.UnpostedInterest),
				InterestOutstanding:         numericToString(financial.InterestOutstanding),
				PenaltyOutstanding:          numericToString(financial.PenaltyOutstanding),
				TotalOutstanding:            numericToString(financial.TotalOutstanding),
				Received:                    numericToString(financial.Received),
				PrincipalPaid:               numericToString(financial.PrincipalPaid),
				InterestPaid:                numericToString(financial.InterestPaid),
				PenaltyPaid:                 numericToString(financial.PenaltyPaid),
				Overpayment:                 numericToString(financial.Overpayment),
				AvailableCredit:             numericToString(financial.AvailableCredit),
				NextMonthInterest:           numericToString(financial.NextMonthInterest),
				AsOfPeriod:                  financial.AsOfPeriod.Time.Format("2006-01-02"),
			},
		},
	}, nil

}

func (h *Handlers) ListLoans(ctx context.Context, req *loanv1.ListLoansRequest) (*loanv1.ListLoansResponse, error) {
	actor, _ := auth.PrincipalFromContext(ctx)
	branchID := int64(defaultBranchID)
	if actor.Role != "manager" && actor.Role != "system_admin" {
		branchID = actor.BranchID
	}
	const (
		defaultPageSize = 50
		maxPageSize     = 1000
	)

	limit := req.GetPageSize()

	switch {
	case limit <= 0:
		limit = defaultPageSize
	case limit > maxPageSize:
		limit = maxPageSize
	}

	cursorTS, cursorID, err := decodeCursor(req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}

	var memberID pgtype.UUID
	if req.GetMemberId() != "" {
		memberID, err = stringToUUID(req.GetMemberId())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid member_id")
		}
	}

	loans, err := h.store.ListLoansByBranch(ctx, loansqlc.ListLoansByBranchParams{
		BranchID: branchID,
		MemberID: memberID,
		Limit:    limit + 1,
		Column2:  cursorTS,
		ID:       cursorID,
	})

	if err != nil {
		slog.ErrorContext(ctx, "list loans failed", "branch_id", branchID, "error", err)
		return nil, mapServiceError(err)
	}

	resp := loanv1.ListLoansResponse{}

	hasMore := len(loans) > int(limit)

	if hasMore {
		last := loans[limit-1]

		token, err := encodeCursor(last.Loan.CreatedAt, last.Loan.ID)
		if err != nil {
			return nil, status.Error(codes.Internal, "failed to encode next page token")
		}

		resp.NextPageToken = token

		// drop the look ahead row from response
		loans = loans[:limit]
	}

	resp.Loans = make([]*loanv1.Loan, 0, len(loans))

	for _, loan := range loans {

		branchID := strconv.Itoa(int(loan.Loan.BranchID))
		loanPrincipal := numericToString(loan.Loan.Principal)
		outstandingPrincipal := numericToString(loan.OutstandingPrincipal)

		slog.Info("outstanding principal", "principal", outstandingPrincipal)

		interestRate := numericToString(loan.Loan.InterestRate)
		availableCredit := numericToString(loan.AvailableCredit)

		resp.Loans = append(resp.Loans, &loanv1.Loan{
			MemberId:              loan.Loan.MemberID.String(),
			BranchId:              branchID,
			Principal:             loanPrincipal,
			OutstandingPrincipal:  &outstandingPrincipal,
			AvailableCredit:       &availableCredit,
			Id:                    loan.Loan.ID.String(),
			InterestRate:          interestRate,
			RepaymentPeriodMonths: loan.Loan.RepaymentPeriodMonths,
			Status:                loanStatusToProto(loan.Loan.Status),
			DisbursedAt:           timestamppb.New(loan.Loan.DisbursedAt.Time),
			CreatedAt:             timestamppb.New(loan.Loan.CreatedAt.Time),
			UpdatedAt:             timestamppb.New(loan.Loan.UpdatedAt.Time),
			UpdatedBy:             loan.Loan.UpdatedBy.String(),
			PreviousStatus:        string(loan.Loan.PreviousStatus.LoanStatus),
			MemberNumber:          loan.MemberNumber,
			MemberName:            loan.MemberName.String,
			NationalId:            loan.NationalID,
		})
	}

	return &resp, nil

}

// TODO-previous status is giving an empty status ie ""
func (h *Handlers) GetLoanStatus(ctx context.Context, req *loanv1.GetLoanStatusRequest) (*loanv1.GetLoanStatusResponse, error) {
	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	loanStatus, err := h.service.GetLoanStatus(ctx, loanID)
	if err != nil {
		return nil, mapServiceError(err)
	}

	return &loanv1.GetLoanStatusResponse{
		Status: loanStatusToProto(loanStatus.Status),
	}, nil

}

func (h *Handlers) AddGuarantor(ctx context.Context, req *loanv1.AddGuarantorRequest) (*loanv1.AddGuarantorResponse, error) {
	if req.GetGuaranteedAmount() == "" {
		return nil, status.Error(codes.InvalidArgument, "guaranteed amount is required")
	}

	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}

	if req.GetGuarantorId() == "" {
		return nil, status.Error(codes.InvalidArgument, "guarantor id is required")
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}
	guarantorID, err := stringToUUID(req.GetGuarantorId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid guarantor_id")
	}

	guaranteedAmount, err := parseNumeric(req.GuaranteedAmount)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "guaranteed amount must be a valid numeric value")
	}

	guarantor, err := h.service.AddGuarantor(ctx, loanID, guarantorID, guaranteedAmount)
	if err != nil {
		return nil, mapServiceError(err)
	}

	return &loanv1.AddGuarantorResponse{
		Status:    guarantorStatusToProto(guarantor.Status),
		CreatedAt: timestamppb.New(guarantor.CreatedAt.Time),
	}, nil

}

func (h *Handlers) RemoveGuarantor(ctx context.Context, req *loanv1.RemoveGuarantorRequest) (*loanv1.RemoveGuarantorResponse, error) {
	if req.GetGuarantorId() == "" {
		return nil, status.Error(codes.InvalidArgument, "guarantor id is required")
	}

	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}

	guarantorID, err := stringToUUID(req.GetGuarantorId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid guarantor_id")
	}
	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	actor, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authenticated staff member is required")
	}
	if err := h.service.RemoveGuarantor(ctx, loanID, guarantorID, actor.ID); err != nil {
		return nil, mapServiceError(err)
	}

	return &loanv1.RemoveGuarantorResponse{Success: true}, nil
}

func (h *Handlers) ApproveGuarantor(ctx context.Context, req *loanv1.ApproveGuarantorRequest) (*loanv1.ApproveGuarantorResponse, error) {
	if req.GetGuarantorId() == "" {
		return nil, status.Error(codes.InvalidArgument, "guarantor id is required")
	}

	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}
	guarantorID, err := stringToUUID(req.GetGuarantorId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid guarantor_id")
	}
	actor, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authenticated admin is required")
	}

	guarantorApproval, err := h.service.ApproveGuarantor(ctx, loanID, guarantorID, actor.ID)
	if err != nil {
		return nil, mapServiceError(err)
	}

	return &loanv1.ApproveGuarantorResponse{
		NewStatus:  guarantorStatusToProto(guarantorApproval.Status),
		ApprovedAt: timestamppb.New(guarantorApproval.ApprovedAt.Time),
	}, nil

}
func (h *Handlers) ListGuarantors(ctx context.Context, req *loanv1.ListGuarantorsRequest) (*loanv1.ListGuarantorsResponse, error) {
	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}

	const (
		defaultPageSize = 50
		maxPageSize     = 1000
	)

	limit := req.GetPageSize()
	switch {
	case limit <= 0:
		limit = defaultPageSize
	case limit > maxPageSize:
		limit = maxPageSize
	}

	cursorTS, cursorID, err := decodeCursor(req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}
	var cursor *LoanCursor
	if req.GetPageToken() != "" {
		cursor = &LoanCursor{CreatedAt: cursorTS, ID: cursorID}
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	guarantors, err := h.service.ListGuarantors(ctx, loanID, cursor, limit+1)
	if err != nil {
		return nil, mapServiceError(err)

	}

	resp := loanv1.ListGuarantorsResponse{}
	hasMore := len(guarantors) > int(limit)

	if hasMore {
		last := guarantors[limit-1]

		token, err := encodeCursor(last.CreatedAt, last.GuarantorID)
		if err != nil {
			return nil, status.Error(codes.Internal, "failed to encode next page token")
		}

		resp.NextPageToken = token

		// drop the look ahead row from the response
		guarantors = guarantors[:limit]
	}

	resp.Guarantors = make([]*loanv1.LoanGuarantor, 0, len(guarantors))

	for _, guarantor := range guarantors {

		resp.Guarantors = append(resp.Guarantors, &loanv1.LoanGuarantor{
			LoanId:           guarantor.LoanID.String(),
			GuarantorId:      guarantor.GuarantorID.String(),
			GuarantorName:    guarantor.GuarantorName,
			GuarantorNumber:  guarantor.GuarantorNumber,
			GuaranteedAmount: numericToString(guarantor.GuaranteedAmount),
			Status:           guarantorStatusToProto(guarantor.Status),
			ApprovedAt:       timestamppb.New(guarantor.ApprovedAt.Time),
			ApprovedBy:       guarantor.ApprovedBy.String(),
			CreatedAt:        timestamppb.New(guarantor.CreatedAt.Time),
		})
	}

	return &resp, nil

}

func (h *Handlers) RecordRepayment(ctx context.Context, req *loanv1.RecordRepaymentRequest) (*loanv1.RecordRepaymentResponse, error) {
	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}
	if req.GetAmount() == "" {
		return nil, status.Error(codes.InvalidArgument, "amount is required")
	}
	if req.GetPaymentGatewayTransactionId() == "" {
		return nil, status.Error(codes.InvalidArgument, "payment gateway transaction id is required")
	}
	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}
	amount, err := parseNumeric(req.GetAmount())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid amount")
	}
	actor, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authenticated admin is required")
	}

	tx, err := h.service.RecordRepayment(ctx, loanID, amount, req.GetPaymentGatewayTransactionId(), actor.ID)
	if err != nil {
		return nil, mapServiceError(err)
	}

	return &loanv1.RecordRepaymentResponse{
		TransactionId: tx.ID.String(),
		RecordedAt:    timestamppb.New(tx.CreatedAt.Time),
		Allocation:    allocationBreakdownToProto(tx.AllocationBreakdown),
	}, nil
}

func (h *Handlers) GetRepaymentSchedule(ctx context.Context, req *loanv1.GetRepaymentScheduleRequest) (*loanv1.GetRepaymentScheduleResponse, error) {
	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	schedules, err := h.service.ListRepaymentSchedules(ctx, loanID)
	if err != nil {
		return nil, mapServiceError(err)
	}

	resp := loanv1.GetRepaymentScheduleResponse{
		Schedule: make([]*loanv1.RepaymentSchedule, 0, len(schedules)),
	}
	for _, schedule := range schedules {
		resp.Schedule = append(resp.Schedule, repaymentScheduleToProto(schedule))
	}
	return &resp, nil
}

func (h *Handlers) GetInstallmentDetails(ctx context.Context, req *loanv1.GetInstallmentDetailsRequest) (*loanv1.GetInstallmentDetailsResponse, error) {
	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}
	if req.GetInstallmentNo() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "installment no is required")
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	schedules, err := h.service.ListRepaymentSchedules(ctx, loanID)
	if err != nil {
		return nil, mapServiceError(err)
	}
	for _, schedule := range schedules {
		if schedule.InstallmentNo == req.GetInstallmentNo() {
			return &loanv1.GetInstallmentDetailsResponse{Installment: repaymentScheduleToProto(schedule)}, nil
		}
	}
	return nil, status.Error(codes.NotFound, "installment not found")
}

func (h *Handlers) GetPaymentHistory(ctx context.Context, req *loanv1.GetPaymentHistoryRequest) (*loanv1.GetPaymentHistoryResponse, error) {
	if req.GetLoanId() == "" {
		return nil, status.Error(codes.InvalidArgument, "loan id is required")
	}
	if req.GetTypeFilter() != loanv1.TransactionType_TRANSACTION_TYPE_UNSPECIFIED {
		return nil, status.Error(codes.InvalidArgument, "transaction type filter is not supported")
	}

	const (
		defaultPageSize = 50
		maxPageSize     = 1000
	)

	limit := req.GetPageSize()
	switch {
	case limit <= 0:
		limit = defaultPageSize
	case limit > maxPageSize:
		limit = maxPageSize
	}

	cursorTS, cursorID, err := decodeCursor(req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}
	var cursor *LoanCursor
	if req.GetPageToken() != "" {
		cursor = &LoanCursor{CreatedAt: cursorTS, ID: cursorID}
	}

	loanID, err := stringToUUID(req.GetLoanId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
	}
	if err := h.requireLoanBranch(ctx, loanID); err != nil {
		return nil, err
	}

	transactions, err := h.service.ListLoanTransactions(ctx, loanID, cursor, limit+1)
	if err != nil {
		return nil, mapServiceError(err)
	}

	resp := loanv1.GetPaymentHistoryResponse{}
	hasMore := len(transactions) > int(limit)
	if hasMore {
		last := transactions[limit-1]
		token, err := encodeCursor(last.CreatedAt, last.ID)
		if err != nil {
			return nil, status.Error(codes.Internal, "failed to encode next page token")
		}
		resp.NextPageToken = token
		transactions = transactions[:limit]
	}

	resp.Transactions = make([]*loanv1.LoanTransaction, 0, len(transactions))
	for _, transaction := range transactions {
		resp.Transactions = append(resp.Transactions, loanTransactionToProto(transaction))
	}
	return &resp, nil
}

func (h *Handlers) GetCreditBalance(ctx context.Context, req *loanv1.GetCreditBalanceRequest) (*loanv1.GetCreditBalanceResponse, error) {
	actor, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "authenticated staff required")
	}
	if req.GetMemberId() == "" {
		return nil, status.Error(codes.InvalidArgument, "member id is required")
	}

	memberID, err := stringToUUID(req.GetMemberId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid member_id")
	}
	branch, err := h.store.GetCreditMemberBranch(ctx, memberID)
	if err != nil || !auth.CanAccessBranch(actor, branch) {
		return nil, status.Error(codes.NotFound, "member not found")
	}

	var loanID pgtype.UUID
	if req.GetLoanId() != "" {
		loanID, err = stringToUUID(req.GetLoanId())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid loan_id")
		}
	}

	var credits []loansqlc.CreditBalance
	if loanID.Valid {
		credits, err = h.store.ListCreditBalancesByLoan(ctx, loanID)
	} else {
		credits, err = h.service.ListCreditBalances(ctx, memberID, 100)
	}
	if err != nil {
		return nil, mapServiceError(err)
	}

	resp := loanv1.GetCreditBalanceResponse{
		Credits: make([]*loanv1.CreditBalance, 0, len(credits)),
	}
	for _, credit := range credits {
		if !sameUUID(credit.MemberID, memberID) {
			continue
		}
		if loanID.Valid && !sameUUID(credit.LoanID, loanID) {
			continue
		}
		funds, err := h.store.GetCreditFunds(ctx, credit.ID)
		if err != nil {
			return nil, mapServiceError(err)
		}
		row := creditBalanceToProto(credit)
		available := numericToScale(funds.Amount, -4)
		available.Sub(available, numericToScale(funds.Reserved, -4))
		available.Sub(available, numericToScale(funds.Used, -4))
		if credit.Status != loansqlc.CreditBalanceStatusAvailable || available.Sign() < 0 {
			available.SetInt64(0)
		}
		row.AvailableAmount = decimalStringFromScale(available, -4)
		row.ReservedAmount = numericToString(funds.Reserved)
		row.UsedAmount = numericToString(funds.Used)
		resp.Credits = append(resp.Credits, row)
	}
	return &resp, nil
}

// RequestCreditWithdrawal preserves the existing API while sharing reservation rules.
// Without delegation, old callers could bypass the same credit spending lock.
func (h *Handlers) RequestCreditWithdrawal(ctx context.Context, req *loanv1.RequestCreditWithdrawalRequest) (*loanv1.RequestCreditWithdrawalResponse, error) {
	operation, err := h.ManageCredit(ctx, &loanv1.ManageCreditRequest{OperationId: req.GetIdempotencyKey(), CreditBalanceId: req.GetCreditBalanceId(), Amount: req.GetAmount(), Reason: req.GetReason(), ConsentReference: req.GetConsentReference(), Action: "request_refund"})
	if err != nil {
		return nil, err
	}
	return &loanv1.RequestCreditWithdrawalResponse{Success: true, RequestId: operation.Operation.Id, SubmittedAt: operation.Operation.CreatedAt}, nil
}

func stringToUUID(id string) (pgtype.UUID, error) {
	if id == "" {
		return pgtype.UUID{}, fmt.Errorf("empty uuid")
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("invalid uuid: %w", err)
	}
	return pgtype.UUID{Bytes: [16]byte(parsed), Valid: true}, nil
}

// func resolveBranchID(branchID int64) int64 {
// 	if branchID == 0 {
// 		return defaultBranchID
// 	}
// 	return branchID
// }

func parseNumeric(val string) (pgtype.Numeric, error) {
	var numeric pgtype.Numeric

	if err := numeric.Scan(val); err != nil {
		return pgtype.Numeric{}, fmt.Errorf("parse numeric %q: %w", val, err)
	}
	return numeric, nil
}

func numericToString(n pgtype.Numeric) string {
	if !n.Valid || n.Int == nil {
		return ""
	}

	return decimalStringFromScale(n.Int, n.Exp)
}

func decodeCursor(token string) (pgtype.Timestamptz, pgtype.UUID, error) {
	var ts pgtype.Timestamptz
	var id pgtype.UUID
	if token == "" {
		return ts, id, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return ts, id, fmt.Errorf("invalid page token: %w", err)
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return ts, id, fmt.Errorf("invalid page token")
	}
	t, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return ts, id, fmt.Errorf("invalid page token: %w", err)
	}
	id, err = stringToUUID(parts[1])
	if err != nil {
		return ts, id, err
	}
	return pgtype.Timestamptz{Time: t, Valid: true}, id, nil
}

func encodeCursor(t pgtype.Timestamptz, id pgtype.UUID) (string, error) {
	if !t.Valid || !id.Valid {
		return "", nil
	}
	idStr, err := uuidToString(id)
	if err != nil {
		return "", err
	}
	raw := strings.Join([]string{
		t.Time.UTC().Format(time.RFC3339Nano),
		idStr,
	}, "|")
	return base64.RawURLEncoding.EncodeToString([]byte(raw)), nil
}

func uuidToString(id pgtype.UUID) (string, error) {
	if !id.Valid {
		return "", fmt.Errorf("invalid uuid")
	}
	return uuid.UUID(id.Bytes).String(), nil
}

func repaymentScheduleToProto(schedule loansqlc.RepaymentSchedule) *loanv1.RepaymentSchedule {
	return &loanv1.RepaymentSchedule{
		Id:            schedule.ID.String(),
		LoanId:        schedule.LoanID.String(),
		InstallmentNo: schedule.InstallmentNo,
		DueDate:       timestamppb.New(schedule.DueDate.Time),
		AmountDue:     numericToString(schedule.AmountDue),
		Status:        repaymentStatusToProto(schedule.Status),
	}
}

func loanStatusToProto(status loansqlc.LoanStatus) loanv1.LoanStatus {
	switch status {
	case loansqlc.LoanStatusPending:
		return loanv1.LoanStatus_LOAN_STATUS_PENDING
	case loansqlc.LoanStatusApproved:
		return loanv1.LoanStatus_LOAN_STATUS_APPROVED
	case loansqlc.LoanStatusRejected:
		return loanv1.LoanStatus_LOAN_STATUS_REJECTED
	case loansqlc.LoanStatusDisbursed:
		return loanv1.LoanStatus_LOAN_STATUS_DISBURSED
	case loansqlc.LoanStatusRestructuring:
		return loanv1.LoanStatus_LOAN_STATUS_RESTRUCTURING
	case loansqlc.LoanStatusActive:
		return loanv1.LoanStatus_LOAN_STATUS_ACTIVE
	case loansqlc.LoanStatusDelinquent:
		return loanv1.LoanStatus_LOAN_STATUS_DELINQUENT
	case loansqlc.LoanStatusClosed:
		return loanv1.LoanStatus_LOAN_STATUS_CLOSED
	case loansqlc.LoanStatusWrittenOff:
		return loanv1.LoanStatus_LOAN_STATUS_WRITTEN_OFF
	case loansqlc.LoanStatusManualReview:
		return loanv1.LoanStatus_LOAN_STATUS_MANUAL_REVIEW
	default:
		return loanv1.LoanStatus_LOAN_STATUS_UNSPECIFIED
	}
}

func guarantorStatusToProto(status loansqlc.GuarantorStatus) loanv1.GuarantorStatus {
	switch status {
	case loansqlc.GuarantorStatusPending:
		return loanv1.GuarantorStatus_GUARANTOR_STATUS_PENDING
	case loansqlc.GuarantorStatusApproved:
		return loanv1.GuarantorStatus_GUARANTOR_STATUS_APPROVED
	case loansqlc.GuarantorStatusRejected:
		return loanv1.GuarantorStatus_GUARANTOR_STATUS_REJECTED
	default:
		return loanv1.GuarantorStatus_GUARANTOR_STATUS_UNSPECIFIED
	}
}

func allocationBreakdownToProto(raw []byte) *loanv1.AllocationBreakdown {
	var allocation struct {
		Principal string `json:"principal"`
		Interest  string `json:"interest"`
		Penalty   string `json:"penalty"`
		Credit    string `json:"credit"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &allocation); err != nil {
			return &loanv1.AllocationBreakdown{}
		}
	}
	return &loanv1.AllocationBreakdown{
		Principal: allocation.Principal,
		Interest:  allocation.Interest,
		Penalty:   allocation.Penalty,
		Credit:    allocation.Credit,
	}
}

func repaymentStatusToProto(status loansqlc.RepaymentScheduleStatus) loanv1.RepaymentStatus {
	switch status {
	case loansqlc.RepaymentScheduleStatusUpcoming:
		return loanv1.RepaymentStatus_REPAYMENT_STATUS_UPCOMING
	case loansqlc.RepaymentScheduleStatusDue:
		return loanv1.RepaymentStatus_REPAYMENT_STATUS_DUE
	case loansqlc.RepaymentScheduleStatusPaid:
		return loanv1.RepaymentStatus_REPAYMENT_STATUS_PAID
	case loansqlc.RepaymentScheduleStatusMissed:
		return loanv1.RepaymentStatus_REPAYMENT_STATUS_MISSED
	case loansqlc.RepaymentScheduleStatusPartial:
		return loanv1.RepaymentStatus_REPAYMENT_STATUS_PARTIAL
	default:
		return loanv1.RepaymentStatus_REPAYMENT_STATUS_UNSPECIFIED
	}
}

func loanTransactionToProto(tx loansqlc.LoanTransaction) *loanv1.LoanTransaction {
	var gatewayID string
	if tx.PaymentGatewayTransactionID.Valid {
		gatewayID = tx.PaymentGatewayTransactionID.String
	}
	return &loanv1.LoanTransaction{
		Type:                        string(tx.Type),
		Amount:                      numericToString(tx.Amount),
		ReferenceId:                 tx.ReferenceID.String(),
		PaymentGatewayTransactionId: gatewayID,
		CreatedAt:                   timestamppb.New(tx.CreatedAt.Time),
		CreatedBy:                   tx.CreatedBy.String(),
		LoanId:                      tx.LoanID.String(),
		TransactionId:               tx.ID.String(),
		Allocation:                  allocationBreakdownToProto(tx.AllocationBreakdown),
	}
}

func creditBalanceToProto(credit loansqlc.CreditBalance) *loanv1.CreditBalance {
	return &loanv1.CreditBalance{
		Id:             credit.ID.String(),
		MemberId:       credit.MemberID.String(),
		LoanId:         credit.LoanID.String(),
		Amount:         numericToString(credit.Amount),
		Source:         string(credit.Source),
		Status:         creditStatusToProto(credit.Status),
		CreatedAt:      timestamppb.New(credit.CreatedAt.Time),
		LastActivityAt: timestamppb.New(credit.LastActivityAt.Time),
	}
}

func creditStatusToProto(status loansqlc.CreditBalanceStatus) loanv1.CreditStatus {
	switch status {
	case loansqlc.CreditBalanceStatusAvailable:
		return loanv1.CreditStatus_CREDIT_STATUS_AVAILABLE
	case loansqlc.CreditBalanceStatusFrozen:
		return loanv1.CreditStatus_CREDIT_STATUS_FROZEN
	case loansqlc.CreditBalanceStatusWithdrawn:
		return loanv1.CreditStatus_CREDIT_STATUS_WITHDRAWN
	default:
		return loanv1.CreditStatus_CREDIT_STATUS_UNSPECIFIED
	}
}
