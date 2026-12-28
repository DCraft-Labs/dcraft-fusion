"""
Authentication API endpoints
Login, logout, register, token refresh, user management
"""
from fastapi import APIRouter, Depends, HTTPException, status, Request
from fastapi.security import HTTPAuthorizationCredentials
from sqlalchemy.orm import Session
from sqlalchemy import func, select
from typing import Optional
from datetime import datetime, timedelta, timezone
import hashlib
from uuid import UUID

from app.database import get_db
from app.models.auth import User, RefreshToken, AuditLog
from app.schemas.auth import (
    LoginRequest,
    TokenResponse,
    RefreshTokenRequest,
    LogoutRequest,
    UserCreate,
    UserUpdate,
    UserResponse,
    UserWithRoles,
    CurrentUserResponse,
    CustomerChange,
    EmailChange,
    PasswordChangeRequest,
)
from app.auth.password import hash_password, verify_password
from app.auth.jwt import (
    create_access_token,
    create_refresh_token,
    decode_token,
)
from app.auth.rbac import get_user_roles, get_user_permissions
from app.auth.dependencies import CurrentUser, get_current_superuser, get_current_user, get_signed_in_user
from app.auth.sign_in import REFUSED, clear_attempts, client_address, password_is_right, refuse_busy_address
from app.config import settings


router = APIRouter(prefix="/auth", tags=["Authentication"])


# ============================================================================
# Helper Functions
# ============================================================================

def create_audit_log(
    db: Session,
    action: str,
    status: str,
    user_id: Optional[str] = None,
    username: Optional[str] = None,
    resource_type: Optional[str] = None,
    resource_id: Optional[str] = None,
    details: Optional[dict] = None,
    ip_address: Optional[str] = None,
):
    """Create audit log entry"""
    log = AuditLog(
        user_id=user_id,
        username=username,
        action=action,
        resource_type=resource_type,
        resource_id=resource_id,
        status=status,
        details=details or {},
        ip_address=ip_address,
    )
    db.add(log)
    db.commit()


def _address_taken(db: Session, email: str, except_user=None) -> bool:
    """Upper and lower case count as the same address, as they do for sign-in and rights."""
    query = select(User.user_id).where(func.lower(User.email) == email.lower())
    if except_user is not None:
        query = query.where(User.user_id != except_user)
    return db.execute(query.limit(1)).first() is not None


def _change_address(db: Session, user: User, email: str, by: CurrentUser) -> None:
    """The caller has checked that ``by`` is an administrator, and commits."""
    if _address_taken(db, email, except_user=user.user_id):
        raise HTTPException(status_code=status.HTTP_400_BAD_REQUEST, detail="Email already exists")
    user.email = email
    user.is_email_verified = False
    db.add(AuditLog(user_id=by.user_id, username=by.username, action="user_email_changed", status="success",
                    resource_type="user", resource_id=str(user.user_id), details={}))


async def store_refresh_token(
    db: Session,
    user_id: str,
    token: str,
    device_info: Optional[dict] = None,
) -> RefreshToken:
    """Store refresh token in database"""
    # Hash the token for storage
    token_hash = hashlib.sha256(token.encode()).hexdigest()
    
    # Create refresh token record
    refresh_token = RefreshToken(
        user_id=user_id,
        token_hash=token_hash,
        expires_at=datetime.utcnow() + timedelta(days=7),
        device_info=device_info or {},
    )
    db.add(refresh_token)
    db.commit()
    db.refresh(refresh_token)
    return refresh_token


async def revoke_refresh_token(db: Session, token: str) -> bool:
    """Revoke a refresh token"""
    token_hash = hashlib.sha256(token.encode()).hexdigest()
    
    stmt = select(RefreshToken).where(
        RefreshToken.token_hash == token_hash,
        RefreshToken.is_revoked == False,
    )
    result = db.execute(stmt)
    refresh_token = result.scalar_one_or_none()
    
    if refresh_token:
        refresh_token.is_revoked = True
        refresh_token.revoked_at = datetime.utcnow()
        db.commit()
        return True
    return False


async def validate_refresh_token(db: Session, token: str) -> Optional[RefreshToken]:
    """Validate refresh token"""
    token_hash = hashlib.sha256(token.encode()).hexdigest()
    
    stmt = select(RefreshToken).where(
        RefreshToken.token_hash == token_hash,
        RefreshToken.is_revoked == False,
        RefreshToken.expires_at > datetime.utcnow(),
    )
    result = db.execute(stmt)
    return result.scalar_one_or_none()


# ============================================================================
# Authentication Endpoints
# ============================================================================

@router.post("/register", response_model=UserResponse, status_code=status.HTTP_201_CREATED)
async def register(
    user_data: UserCreate,
    request: Request,
    db: Session = Depends(get_db),
):
    """
    Register a new user.

    Requires an authenticated superuser token unless settings.ALLOW_PUBLIC_REGISTRATION
    is True. Privileged fields (is_superuser, bank_id, sub_tenant_id) are always ignored.
    """
    from app.config import settings as app_settings

    if not app_settings.ALLOW_PUBLIC_REGISTRATION:
        is_admin = False
        scheme, _, token = (request.headers.get("authorization") or "").partition(" ")
        if scheme.lower() == "bearer":
            try:
                is_admin = (await get_signed_in_user(HTTPAuthorizationCredentials(scheme=scheme, credentials=token.strip()), db)).is_superuser
            except HTTPException:
                pass
        if not is_admin:
            raise HTTPException(
                status_code=status.HTTP_403_FORBIDDEN,
                detail="Public registration is disabled (superuser token required)",
            )

    # Check if username already exists
    stmt = select(User).where(User.username == user_data.username)
    existing_user = db.execute(stmt).scalar_one_or_none()
    if existing_user:
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail="Username already exists",
        )
    
    # Check if email already exists
    if _address_taken(db, user_data.email):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail="Email already exists",
        )
    
    # Hash password
    password_hash = hash_password(user_data.password)
    
    # Create user — never trust client-supplied privilege/tenant fields
    user = User(
        username=user_data.username,
        email=user_data.email,
        password_hash=password_hash,
        first_name=user_data.first_name,
        last_name=user_data.last_name,
        bank_id=None,
        sub_tenant_id=None,
        is_superuser=False,
    )
    
    db.add(user)
    db.commit()
    db.refresh(user)
    
    # Audit log
    create_audit_log(
        db=db,
        action="user_registered",
        status="success",
        user_id=str(user.user_id),
        username=user.username,
        resource_type="user",
        resource_id=str(user.user_id),
        ip_address=client_address(request),
    )
    
    return user


@router.post("/login", response_model=TokenResponse)
async def login(
    credentials: LoginRequest,
    request: Request,
    db: Session = Depends(get_db),
):
    """
    Login with username/email and password
    
    Returns access token and refresh token.
    Access token expires in 30 minutes, refresh token in 7 days.
    """
    address = client_address(request)
    refuse_busy_address(db, address)

    # A username can look like the address of somebody else. Then the username counts.
    stmt = select(User).where(
        (User.username == credentials.username) | (User.email == credentials.username)
    ).order_by((User.username == credentials.username).desc()).limit(1)
    user = db.execute(stmt).scalar_one_or_none()

    problem = password_is_right(db, user, credentials.password)
    if problem:
        create_audit_log(
            db=db,
            action="login_failed",
            status="failure",
            user_id=str(user.user_id) if user else None,
            username=user.username if user else credentials.username,
            details={"reason": problem},
            ip_address=address,
        )
        raise HTTPException(status_code=status.HTTP_401_UNAUTHORIZED, detail=REFUSED)
    clear_attempts(user)
    db.commit()

    # Check if account is active
    if not user.is_active:
        create_audit_log(
            db=db,
            action="login_failed",
            status="failure",
            user_id=str(user.user_id),
            username=user.username,
            details={"reason": "account_inactive"},
            ip_address=client_address(request),
        )
        raise HTTPException(
            status_code=status.HTTP_403_FORBIDDEN,
            detail="Account is inactive",
        )
    
    # Get user roles and permissions
    roles = await get_user_roles(db, str(user.user_id))
    permissions = await get_user_permissions(db, str(user.user_id))
    
    # Create tokens
    access_token = create_access_token(
        user_id=str(user.user_id),
        username=user.username,
        bank_id=str(user.bank_id) if user.bank_id else None,
        sub_tenant_id=str(user.sub_tenant_id) if user.sub_tenant_id else None,
        roles=roles,
        permissions=permissions,
        is_superuser=user.is_superuser,
        password_changed_at=user.password_changed_at,
    )
    
    refresh_token = create_refresh_token(
        user_id=str(user.user_id),
        username=user.username,
    )
    
    # Store refresh token
    device_info = {
        "user_agent": request.headers.get("user-agent"),
        "ip_address": client_address(request),
    }
    await store_refresh_token(db, str(user.user_id), refresh_token, device_info)
    
    # Update user last login
    user.last_login_at = datetime.now(timezone.utc)
    db.commit()
    
    # Audit log - successful login
    create_audit_log(
        db=db,
        action="login_success",
        status="success",
        user_id=str(user.user_id),
        username=user.username,
        details={"roles": roles},
        ip_address=client_address(request),
    )
    # Canonical action name expected by scripts/e2e/audit_metadata.py
    create_audit_log(
        db=db,
        action="user.login",
        status="success",
        user_id=str(user.user_id),
        username=user.username,
        resource_type="user",
        resource_id=str(user.user_id),
        details={"roles": roles},
        ip_address=client_address(request),
    )
    
    return TokenResponse(
        access_token=access_token,
        refresh_token=refresh_token,
        token_type="bearer",
        expires_in=settings.JWT_EXPIRATION_MINUTES * 60,
    )


@router.post("/refresh", response_model=TokenResponse)
async def refresh_token(
    refresh_request: RefreshTokenRequest,
    request: Request,
    db: Session = Depends(get_db),
):
    """
    Refresh access token using refresh token
    
    Exchange a valid refresh token for a new access token.
    """
    # Validate refresh token
    token_record = await validate_refresh_token(db, refresh_request.refresh_token)
    if not token_record:
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail="Invalid or expired refresh token",
        )
    
    # Decode token to get user info
    try:
        payload = decode_token(refresh_request.refresh_token)
        user_id = payload.get("sub")
    except Exception as e:
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail="Invalid refresh token",
        )
    
    # Get user
    stmt = select(User).where(User.user_id == user_id)
    user = db.execute(stmt).scalar_one_or_none()
    if not user or not user.is_active:
        raise HTTPException(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail="User not found or inactive",
        )
    
    # Get user roles and permissions
    roles = await get_user_roles(db, str(user.user_id))
    permissions = await get_user_permissions(db, str(user.user_id))
    
    # Create new access token
    access_token = create_access_token(
        user_id=str(user.user_id),
        username=user.username,
        bank_id=str(user.bank_id) if user.bank_id else None,
        sub_tenant_id=str(user.sub_tenant_id) if user.sub_tenant_id else None,
        roles=roles,
        permissions=permissions,
        is_superuser=user.is_superuser,
        password_changed_at=user.password_changed_at,
    )
    
    # Audit log
    create_audit_log(
        db=db,
        action="token_refreshed",
        status="success",
        user_id=str(user.user_id),
        username=user.username,
        ip_address=client_address(request),
    )
    
    return TokenResponse(
        access_token=access_token,
        refresh_token=refresh_request.refresh_token,  # Reuse same refresh token
        token_type="bearer",
        expires_in=settings.JWT_EXPIRATION_MINUTES * 60,
    )


@router.post("/logout", status_code=status.HTTP_204_NO_CONTENT)
async def logout(
    logout_request: LogoutRequest,
    request: Request,
    current_user: CurrentUser = Depends(get_signed_in_user),
    db: Session = Depends(get_db),
):
    """
    Logout user and revoke refresh token
    
    Revokes the provided refresh token or all tokens for the user.
    """
    if logout_request.refresh_token:
        # Revoke specific token
        await revoke_refresh_token(db, logout_request.refresh_token)
    else:
        # Revoke all tokens for user
        stmt = select(RefreshToken).where(
            RefreshToken.user_id == current_user.user_id,
            RefreshToken.is_revoked == False,
        )
        tokens = db.execute(stmt).scalars().all()
        for token in tokens:
            token.is_revoked = True
            token.revoked_at = datetime.utcnow()
        db.commit()
    
    # Audit log
    create_audit_log(
        db=db,
        action="logout",
        status="success",
        user_id=current_user.user_id,
        username=current_user.username,
        ip_address=client_address(request),
    )
    
    return None


@router.get("/me", response_model=CurrentUserResponse)
async def get_current_user_info(
    current_user: CurrentUser = Depends(get_signed_in_user),
    db: Session = Depends(get_db),
):
    """
    Get current authenticated user information
    
    Returns user profile with roles and permissions.
    """
    # Get full user record
    stmt = select(User).where(User.user_id == current_user.user_id)
    user = db.execute(stmt).scalar_one_or_none()
    
    if not user:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail="User not found",
        )
    
    # Compute a single-role string for frontends that expect `role`.
    # superadmin wins; otherwise the first assigned role; fallback "viewer".
    computed_role = "superadmin" if user.is_superuser else (current_user.roles[0] if current_user.roles else "viewer")

    # Build response
    user_response = CurrentUserResponse(
        user_id=user.user_id,
        username=user.username,
        email=user.email,
        first_name=user.first_name,
        last_name=user.last_name,
        bank_id=user.bank_id,
        sub_tenant_id=user.sub_tenant_id,
        is_active=user.is_active,
        is_superuser=user.is_superuser,
        is_email_verified=user.is_email_verified,
        last_login_at=user.last_login_at,
        created_at=user.created_at,
        updated_at=user.updated_at,
        roles=current_user.roles,
        permissions=current_user.permissions,
        role=computed_role,
    )
    
    return user_response


@router.patch("/me", response_model=UserResponse)
async def update_current_user(
    user_update: UserUpdate,
    current_user: CurrentUser = Depends(get_signed_in_user),
    db: Session = Depends(get_db),
):
    """
    Update current user profile

    Everybody may change their own name. The email address decides whose rights a sign-in token
    and AI search give, so only an administrator may change one.
    """
    # Get user
    stmt = select(User).where(User.user_id == current_user.user_id)
    user = db.execute(stmt).scalar_one_or_none()
    
    if not user:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail="User not found",
        )
    
    # Update fields
    if user_update.email is not None and user_update.email != user.email:
        if not user.is_superuser:
            raise HTTPException(
                status_code=status.HTTP_403_FORBIDDEN,
                detail="Only an administrator can change an email address, because it decides which data you may see",
            )
        _change_address(db, user, user_update.email, current_user)
    
    if user_update.first_name is not None:
        user.first_name = user_update.first_name
    
    if user_update.last_name is not None:
        user.last_name = user_update.last_name
    
    db.commit()
    db.refresh(user)
    
    return user


@router.patch("/users/{user_id}/email", response_model=UserResponse)
async def change_user_email(
    user_id: UUID,
    change: EmailChange,
    current_user: CurrentUser = Depends(get_current_user),
    db: Session = Depends(get_db),
):
    """Give a user another email address. Administrators only."""
    if not current_user.is_superuser:
        raise HTTPException(status_code=status.HTTP_403_FORBIDDEN, detail="Only an administrator can change an email address")
    user = db.get(User, user_id)
    if user is None:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail="User not found")
    _change_address(db, user, change.email, current_user)
    db.commit()
    db.refresh(user)
    return user


@router.patch("/users/{user_id}/customer", response_model=UserResponse)
async def assign_customer(
    user_id: UUID,
    change: CustomerChange,
    current_user: CurrentUser = Depends(get_current_superuser),
    db: Session = Depends(get_db),
):
    """Say which customer an account belongs to. Superusers only; without a customer an account sees nothing."""
    user = db.get(User, user_id)
    if user is None:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail="User not found")
    before = {"bank_id": user.bank_id, "sub_tenant_id": user.sub_tenant_id}
    user.bank_id, user.sub_tenant_id, user.of_installation = change.bank_id, change.sub_tenant_id, False
    db.add(AuditLog(user_id=current_user.user_id, username=current_user.username, action="user_customer_changed", status="success",
                    resource_type="user", resource_id=user.user_id,
                    details={"before": {k: v and str(v) for k, v in before.items()}, "after": change.model_dump(mode="json")}))
    db.commit()
    db.refresh(user)
    return user


@router.post("/change-password", status_code=status.HTTP_204_NO_CONTENT)
async def change_password(
    password_change: PasswordChangeRequest,
    current_user: CurrentUser = Depends(get_signed_in_user),
    db: Session = Depends(get_db),
):
    """
    Change current user password
    
    Requires current password verification.
    """
    # Get user
    stmt = select(User).where(User.user_id == current_user.user_id)
    user = db.execute(stmt).scalar_one_or_none()
    
    if not user:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail="User not found",
        )
    
    # Verify current password
    if not verify_password(password_change.current_password, user.password_hash):
        raise HTTPException(
            status_code=status.HTTP_400_BAD_REQUEST,
            detail="Current password is incorrect",
        )
    
    # Signs everybody out who uses this account: refresh tokens are revoked here, and access tokens
    # carry the time of the last change.
    changed_at = datetime.now(timezone.utc)
    user.password_hash = hash_password(password_change.new_password)
    user.password_changed_at = changed_at
    db.query(RefreshToken).filter(
        RefreshToken.user_id == current_user.user_id,
        RefreshToken.is_revoked == False,
    ).update({"is_revoked": True, "revoked_at": changed_at}, synchronize_session=False)
    db.commit()
    
    # Audit log
    create_audit_log(
        db=db,
        action="password_changed",
        status="success",
        user_id=current_user.user_id,
        username=current_user.username,
    )
    
    return None
