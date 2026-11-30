//! `#[derive(ShmLayout)]`.

use proc_macro2::TokenStream;
use quote::{format_ident, quote, quote_spanned};
use syn::{Data, DataEnum, DeriveInput, Fields, GenericParam, Generics, Ident, LitInt, spanned::Spanned};

/// Checks the representation: `C`, optionally with alignments, which it
/// returns; the expansion bounds each by the maximum shared-memory alignment.
///
/// The compiler takes the largest of several alignment hints, across one
/// attribute or several, so every one of them is returned.
fn check_repr(input: &DeriveInput) -> syn::Result<Vec<LitInt>> {
    let mut repr_c = false;
    let mut aligns = Vec::new();
    for attr in input.attrs.iter().filter(|a| a.path().is_ident("repr")) {
        attr.parse_nested_meta(|meta| {
            if meta.path.is_ident("C") {
                repr_c = true;
                Ok(())
            } else if meta.path.is_ident("align") {
                let content;
                syn::parenthesized!(content in meta.input);
                aligns.push(content.parse::<LitInt>()?);
                Ok(())
            } else if meta.path.is_ident("packed") {
                Err(meta.error("ShmLayout rejects repr(packed): fields could be misaligned"))
            } else {
                Err(meta.error("ShmLayout supports only repr(C), optionally with align"))
            }
        })?;
    }
    if repr_c {
        Ok(aligns)
    } else {
        Err(syn::Error::new(input.ident.span(), "ShmLayout requires #[repr(C)]"))
    }
}

/// Implementation generics with inherited and layout bounds in one where
/// clause.
///
/// Shared memory holds only `'static` data, so a lifetime is refused.
fn bind_generics(generics: &Generics, p: &TokenStream) -> syn::Result<Generics> {
    let mut bound = generics.clone();
    let Generics { params, where_clause, .. } = &mut bound;
    for param in params {
        match param {
            GenericParam::Type(ty) => {
                let ident = &ty.ident;
                let mut bounds = core::mem::take(&mut ty.bounds);
                bounds.push(syn::parse_quote!(#p::ShmLayout));
                where_clause
                    .get_or_insert_with(|| syn::WhereClause {
                        where_token: Default::default(),
                        predicates: Default::default(),
                    })
                    .predicates
                    .push(syn::parse_quote!(#ident: #bounds));
            }
            GenericParam::Const(_) => {}
            GenericParam::Lifetime(lifetime) => {
                return Err(syn::Error::new(
                    lifetime.span(),
                    "ShmLayout cannot be derived for a type with a lifetime: shared memory holds only 'static data",
                ));
            }
        }
    }
    Ok(bound)
}

pub fn expand(input: &DeriveInput) -> syn::Result<TokenStream> {
    let name = &input.ident;
    let data = match &input.data {
        Data::Struct(data) => data,
        Data::Enum(data) => return expand_enum(input, data),
        Data::Union(_) => {
            return Err(syn::Error::new(
                name.span(),
                "ShmLayout can only be derived for a struct or an enum",
            ));
        }
    };
    let Fields::Named(fields) = &data.fields else {
        return Err(syn::Error::new(name.span(), "ShmLayout requires named fields"));
    };
    if fields.named.is_empty() {
        return Err(syn::Error::new(
            name.span(),
            "ShmLayout requires at least one field; use `()` for an empty configuration",
        ));
    }
    let aligns = check_repr(input)?;
    let sdk = format_ident!("__yanet_sdk_for_{}", name);
    let core = format_ident!("__yanet_core_for_{}", name);
    let p = quote!(#sdk::__private);

    let generic = !input.generics.params.is_empty();
    let type_params: Vec<_> = input.generics.type_params().map(|param| &param.ident).collect();
    let mut generics = bind_generics(&input.generics, &p)?;
    if generic {
        for field in &fields.named {
            let ty = &field.ty;
            generics.make_where_clause().predicates.push(syn::parse_quote_spanned! {
                ty.span()=> #ty: #p::ShmLayout
            });
        }
    }
    let (impl_generics, ty_generics, where_clause) = generics.split_for_impl();
    let ty = quote!(#name #ty_generics);

    let mut bounds = Vec::new();
    let mut layout_fields = Vec::new();
    for field in &fields.named {
        let ident = field.ident.as_ref().expect("named field");
        let field_ty = &field.ty;
        bounds.push(quote_spanned! {field_ty.span()=>
            __field_is_shm_layout::<#field_ty>();
        });
        let layout_name = ident.to_string();
        layout_fields.push(quote_spanned! {field_ty.span()=>
            #p::LayoutField {
                name: #layout_name,
                offset: #core::mem::offset_of!(#ty, #ident),
                ty: <#field_ty as #p::ShmLayout>::LAYOUT,
            }
        });
    }
    let drop_msg = format!("ShmLayout: `{name}` needs drop; shared-memory types are never dropped");
    let align_msg = format!("ShmLayout: `{name}` is aligned to more than the block allocator's MAX_ALIGN");

    // A non-generic type is checked once here. A generic one cannot name its
    // parameters in a constant, so every alignment it asks for is checked here
    // and a `Drop` impl clashes with the blanket impl below.
    let checks = if generic {
        quote! {
            #(#core::assert!(#aligns <= #p::MAX_ALIGN, #align_msg);)*
            #[allow(dead_code)]
            trait __MustNotImplDrop {}
            #[allow(drop_bounds)]
            impl<__T: #core::ops::Drop> __MustNotImplDrop for __T {}
            impl #impl_generics __MustNotImplDrop for #ty #where_clause {}
        }
    } else {
        quote! {
            #core::assert!(!#core::mem::needs_drop::<#name>(), #drop_msg);
            #core::assert!(#core::mem::align_of::<#name>() <= #p::MAX_ALIGN, #align_msg);
        }
    };

    Ok(quote! {
        #[allow(non_snake_case)]
        extern crate yanet_sdk as #sdk;
        #[allow(non_snake_case)]
        extern crate core as #core;

        const _: () = {
            fn __field_is_shm_layout<T: #p::ShmLayout>() {}
            // Field requirements constrain the implementation's arguments.
            fn __fields #impl_generics () #where_clause {
                #(#bounds)*
            }
            #checks
        };

        // SAFETY: a repr(C) struct, not packed, without drop glue, whose
        // every field is shared-memory data for every argument its bounds
        // admit (checked above), accepts every bit pattern its fields
        // accept. Each field is aligned to at most 64 by its own layout and
        // every alignment hint of the repr is bounded likewise, so the struct
        // is too. Padding is never accessed as data.
        unsafe impl #impl_generics #p::ShmLayout for #ty #where_clause {
            const LAYOUT: &'static #p::LayoutNode = &#p::LayoutNode::of::<Self>(#p::LayoutKind::Struct {
                name: #core::concat!(#core::module_path!(), "::", #core::stringify!(#name)),
                fields: &[#(#layout_fields),*],
                args: &[#(<#type_params as #p::ShmLayout>::LAYOUT),*],
            });
        }
    })
}

/// Checks the representation of an enum: `C`, optionally with the integer
/// of its tag, which it returns.
fn check_enum_repr(input: &DeriveInput) -> syn::Result<Option<Ident>> {
    const INTS: [&str; 8] = ["u8", "u16", "u32", "u64", "i8", "i16", "i32", "i64"];
    let mut repr_c = false;
    let mut int = None;
    for attr in input.attrs.iter().filter(|a| a.path().is_ident("repr")) {
        attr.parse_nested_meta(|meta| {
            if meta.path.is_ident("C") {
                repr_c = true;
                Ok(())
            } else if let Some(ident) = meta
                .path
                .get_ident()
                .filter(|ident| INTS.contains(&ident.to_string().as_str()))
            {
                int = Some(ident.clone());
                Ok(())
            } else {
                Err(meta.error("ShmLayout supports only repr(C) for an enum, optionally with its tag's integer"))
            }
        })?;
    }
    if repr_c {
        Ok(int)
    } else {
        Err(syn::Error::new(
            input.ident.span(),
            "ShmLayout requires #[repr(C)] for an enum: only it fixes where the tag and the fields lie",
        ))
    }
}

/// Derives `ShmLayout` for a `#[repr(C)]` enum.
///
/// The Rust reference defines its layout by a `#[repr(C)]` struct of a
/// fieldless tag enum with the same discriminants and a `#[repr(C)]` union of
/// one `#[repr(C)]` struct per variant. The expansion declares those types,
/// asserts that they lay out as the enum does, and takes every offset and
/// every tag of the description from them.
fn expand_enum(input: &DeriveInput, data: &DataEnum) -> syn::Result<TokenStream> {
    let name = &input.ident;
    if let Some(param) = input.generics.const_params().next() {
        return Err(syn::Error::new(
            param.span(),
            "ShmLayout enums support type parameters, not const parameters",
        ));
    }
    if data.variants.is_empty() {
        return Err(syn::Error::new(name.span(), "ShmLayout requires at least one variant"));
    }
    let int = check_enum_repr(input)?;
    let sdk = format_ident!("__yanet_sdk_for_{}", name);
    let core = format_ident!("__yanet_core_for_{}", name);
    let p = quote!(#sdk::__private);
    let generic = !input.generics.params.is_empty();
    let type_params: Vec<_> = input.generics.type_params().map(|param| &param.ident).collect();
    let mut generics = bind_generics(&input.generics, &p)?;
    let tag_repr = match &int {
        Some(int) => quote!(#[repr(#int)]),
        None => quote!(#[repr(C)]),
    };
    // A C enum is an `int`.
    let signed = int.as_ref().is_none_or(|int| int.to_string().starts_with('i'));

    let mut tags = Vec::new();
    let mut shadows = Vec::new();
    let mut members = Vec::new();
    let mut payload_params = Vec::new();
    let mut payload_types = Vec::new();
    let mut bounds = Vec::new();
    let mut variants = Vec::new();
    for (idx, variant) in data.variants.iter().enumerate() {
        let ident = &variant.ident;
        let fields: Vec<_> = match &variant.fields {
            Fields::Named(fields) => fields.named.iter().collect(),
            Fields::Unit => Vec::new(),
            Fields::Unnamed(_) => {
                return Err(syn::Error::new(
                    ident.span(),
                    "ShmLayout requires named fields or none in each variant",
                ));
            }
        };
        let discriminant = variant.discriminant.as_ref().map(|(eq, expr)| quote!(#eq #expr));
        tags.push(quote!(#ident #discriminant));

        let shadow = format_ident!("__Variant{}", idx);
        let idents: Vec<_> = fields
            .iter()
            .map(|field| field.ident.as_ref().expect("named field"))
            .collect();
        let types: Vec<_> = fields.iter().map(|field| &field.ty).collect();
        // Each shadow is generic over its fields, not the enum's parameters.
        // A variant may use only some parameters or no parameters at all.
        let params: Vec<_> = (0..fields.len())
            .map(|field| format_ident!("__Field{}", field))
            .collect();
        let (parameters, shadow_ty) = if fields.is_empty() {
            (quote!(), quote!(#shadow))
        } else {
            (quote!(<#(#params),*>), quote!(#shadow<#(#types),*>))
        };
        shadows.push(quote! {
            #[repr(C)]
            struct #shadow #parameters { #(#idents: #params),* }
        });
        if !fields.is_empty() {
            let member = format_ident!("v{}", idx);
            let param = format_ident!("__VariantData{}", idx);
            members.push(quote!(#member: #core::mem::ManuallyDrop<#param>));
            payload_params.push(param);
            payload_types.push(shadow_ty.clone());
        }
        for ty in &types {
            if generic {
                generics.make_where_clause().predicates.push(syn::parse_quote_spanned! {
                    ty.span()=> #ty: #p::ShmLayout
                });
            }
            bounds.push(quote_spanned! {ty.span()=>
                __field_is_shm_layout::<#ty>();
            });
        }
        let layout_fields = idents.iter().zip(&types).map(|(ident, ty)| {
            let layout_name = ident.to_string();
            quote_spanned! {ty.span()=>
                #p::LayoutField {
                    name: #layout_name,
                    offset: #core::mem::offset_of!(#shadow_ty, #ident),
                    ty: <#ty as #p::ShmLayout>::LAYOUT,
                }
            }
        });
        variants.push(quote! {
            #p::LayoutVariant {
                name: #core::stringify!(#ident),
                tag: __Tag::#ident as u64,
                fields: &#p::LayoutNode::of::<#shadow_ty>(#p::LayoutKind::Struct {
                    name: #core::concat!(
                        #core::module_path!(), "::", #core::stringify!(#name), "::", #core::stringify!(#ident)
                    ),
                    fields: &[#(#layout_fields),*],
                    args: &[],
                }),
            }
        });
    }
    let (impl_generics, ty_generics, where_clause) = generics.split_for_impl();
    let enum_ty = quote!(#name #ty_generics);
    let variant_tags = data.variants.iter().map(|variant| &variant.ident);
    let count = data.variants.len();

    // Without a field, the enum is its tag alone, as a fieldless C enum.
    let (repr, repr_ty, payload) = if members.is_empty() {
        (quote!(), quote!(__Tag), quote!(#core::mem::size_of::<#enum_ty>()))
    } else {
        let repr_ty = quote!(__Repr<__Payload<#(#payload_types),*>>);
        (
            quote! {
                #[repr(C)]
                union __Payload<#(#payload_params),*> { #(#members),* }
                #[repr(C)]
                struct __Repr<__P> {
                    tag: __Tag,
                    payload: __P,
                }
            },
            repr_ty.clone(),
            quote!(#core::mem::offset_of!(#repr_ty, payload)),
        )
    };

    let drop_msg = format!("ShmLayout: `{name}` needs drop; shared-memory types are never dropped");
    let align_msg = format!("ShmLayout: `{name}` is aligned to more than the block allocator's MAX_ALIGN");
    let repr_msg = format!("ShmLayout: `{name}` is not laid out as its repr(C) definition");
    let zero_msg = format!("ShmLayout: no variant of `{name}` has the tag 0, so zeroed memory would hold no value");
    let layout_checks = quote! {
        #core::assert!(!#core::mem::needs_drop::<#enum_ty>(), #drop_msg);
        #core::assert!(#core::mem::align_of::<#enum_ty>() <= #p::MAX_ALIGN, #align_msg);
        #core::assert!(
            #core::mem::size_of::<#repr_ty>() == #core::mem::size_of::<#enum_ty>()
                && #core::mem::align_of::<#repr_ty>() == #core::mem::align_of::<#enum_ty>(),
            #repr_msg
        );
    };
    let declaration_checks = if generic {
        quote! {
            trait __MustNotImplDrop {}
            #[allow(drop_bounds)]
            impl<__T: #core::ops::Drop> __MustNotImplDrop for __T {}
            impl #impl_generics __MustNotImplDrop for #enum_ty #where_clause {}
        }
    } else {
        layout_checks.clone()
    };

    Ok(quote! {
        #[allow(non_snake_case)]
        extern crate yanet_sdk as #sdk;
        #[allow(non_snake_case)]
        extern crate core as #core;

        #[allow(dead_code)]
        const _: () = {
            #tag_repr
            #[derive(Clone, Copy)]
            enum __Tag { #(#tags),* }
            #(#shadows)*
            #repr

            fn __field_is_shm_layout<T: #p::ShmLayout>() {}
            fn __fields #impl_generics () #where_clause {
                #(#bounds)*
            }
            #declaration_checks
            const __TAGS: [u64; #count] = [#(__Tag::#variant_tags as u64),*];
            let mut idx = 0;
            while idx < #count && __TAGS[idx] != 0 {
                idx += 1;
            }
            #core::assert!(idx < #count, #zero_msg);

            // SAFETY: a repr(C) enum whose fields implement ShmLayout under
            // these bounds, with no Drop implementation. Its fields accept
            // every bit pattern their layouts accept and align to at most 64.
            // Its tag is valid for every value its producers write, which
            // are the variants' tags, and for zero (asserted above). Each
            // instantiated description checks the layout against Rust's
            // repr(C) definition and rejects zero-sized type arguments.
            // Padding is never accessed as data.
            unsafe impl #impl_generics #p::ShmLayout for #enum_ty #where_clause {
                const LAYOUT: &'static #p::LayoutNode = &#p::LayoutNode::of::<Self>(#p::LayoutKind::Enum {
                    name: #core::concat!(#core::module_path!(), "::", #core::stringify!(#name)),
                    tag: &#p::LayoutNode::of::<__Tag>(#p::LayoutKind::Int { signed: #signed, atomic: false }),
                    payload: const {
                        #layout_checks
                        #(
                            #core::assert!(
                                #core::mem::size_of::<#type_params>() != 0,
                                #core::concat!("ShmLayout: enum type argument `", #core::stringify!(#type_params), "` must have nonzero size")
                            );
                        )*
                        #payload
                    },
                    variants: &[#(#variants),*],
                    args: &[#(<#type_params as #p::ShmLayout>::LAYOUT),*],
                });
            }
        };
    })
}
