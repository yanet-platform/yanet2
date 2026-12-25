//! `#[derive(ShmLayout)]`.

use proc_macro2::{Span, TokenStream};
use quote::{format_ident, quote, quote_spanned};
use syn::{Data, DataEnum, DeriveInput, Fields, Generics, Ident, Lifetime, LitInt, Type, spanned::Spanned};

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

/// A stored associated type can be `'static` even when the type that
/// selects it is not. Constrain the complete shared type as well.
fn bind_generics(input: &DeriveInput) -> syn::Result<Generics> {
    if let Some(lifetime) = input.generics.lifetimes().next() {
        return Err(syn::Error::new(
            lifetime.span(),
            "ShmLayout cannot be derived for a type with a lifetime: shared memory holds only 'static data",
        ));
    }
    let mut bound = input.generics.clone();
    if input.generics.type_params().next().is_some() {
        let name = &input.ident;
        let (_, args, _) = input.generics.split_for_impl();
        bound
            .make_where_clause()
            .predicates
            .push(syn::parse_quote!(#name #args: 'static));
    }
    Ok(bound)
}

/// Implements `AddressFree` for the type where every one of its fields does.
///
/// The bounds name a lifetime no field has. The compiler refuses a bound
/// without parameters that does not hold, but leaves one over a lifetime to
/// whoever asks for the trait. So a type that holds a relative pointer still
/// derives its layout and is only not address-free.
fn expand_address_free<'a>(
    ty: &TokenStream,
    layout: &Generics,
    fields: impl Iterator<Item = &'a Type>,
    p: &TokenStream,
) -> TokenStream {
    let mut generics = layout.clone();
    let any = Lifetime::new("'__any", Span::mixed_site());
    for field in fields {
        generics.make_where_clause().predicates.push(syn::parse_quote_spanned! {
            field.span()=> for<#any> #field: #p::AddressFree
        });
    }
    let (impl_generics, _, where_clause) = generics.split_for_impl();
    quote! {
        // SAFETY: the fields hold no relative pointer (the bounds), and the
        // type adds only padding and the tag of an enum to them.
        unsafe impl #impl_generics #p::AddressFree for #ty #where_clause {}
    }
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
    let mut generics = bind_generics(input)?;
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
    let address_free = expand_address_free(&ty, &generics, fields.named.iter().map(|field| &field.ty), &p);

    let bounds = fields.named.iter().map(|field| {
        let field_ty = &field.ty;
        quote_spanned! {field_ty.span()=>
            __field_is_shm_layout::<#field_ty>();
        }
    });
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
        unsafe impl #impl_generics #p::ShmLayout for #ty #where_clause {}

        #address_free
    })
}

/// Checks the representation of an enum and returns the integer of its
/// tag, if it names one.
///
/// An enum with fields needs `C`, optionally with that integer: only it
/// fixes where the tag and the fields lie. A fieldless enum may instead
/// take the integer alone, as `#[repr(u8)]`, which gives it the size and
/// alignment of that integer. The compiler refuses `C` beside an integer
/// on a fieldless enum.
fn check_enum_repr(input: &DeriveInput, data: &DataEnum) -> syn::Result<Option<Ident>> {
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
                Err(meta.error(
                    "ShmLayout supports only repr(C) for an enum, optionally with its tag's integer, or that integer alone for a fieldless enum",
                ))
            }
        })?;
    }
    let fieldless = data
        .variants
        .iter()
        .all(|variant| matches!(variant.fields, Fields::Unit));
    if repr_c || (fieldless && int.is_some()) {
        Ok(int)
    } else {
        Err(syn::Error::new(
            input.ident.span(),
            "ShmLayout requires #[repr(C)] for an enum: only it fixes where the tag and the fields lie, and a fieldless enum may take its tag's integer alone, as #[repr(u8)]",
        ))
    }
}

/// Derives `ShmLayout` for a `#[repr(C)]` enum, or for a fieldless enum
/// with a primitive representation.
///
/// The Rust reference fixes where a `#[repr(C)]` enum keeps its tag and its
/// fields, and that a fieldless enum with a primitive representation is
/// that integer, so the expansion only checks what makes every value C may hold
/// a valid one: shared-memory fields, no drop, an alignment within the bound,
/// and a variant whose tag is zero, so that zeroed memory holds a value.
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
    let int = check_enum_repr(input, data)?;
    let sdk = format_ident!("__yanet_sdk_for_{}", name);
    let core = format_ident!("__yanet_core_for_{}", name);
    let p = quote!(#sdk::__private);
    let generic = !input.generics.params.is_empty();
    let mut generics = bind_generics(input)?;
    let tag_repr = match &int {
        Some(int) => quote!(#[repr(#int)]),
        None => quote!(#[repr(C)]),
    };

    let mut tags = Vec::new();
    let mut bounds = Vec::new();
    let mut held = Vec::new();
    for variant in &data.variants {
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
        for field in fields {
            let ty = &field.ty;
            if generic {
                generics.make_where_clause().predicates.push(syn::parse_quote_spanned! {
                    ty.span()=> #ty: #p::ShmLayout
                });
            }
            bounds.push(quote_spanned! {ty.span()=>
                __field_is_shm_layout::<#ty>();
            });
            held.push(ty);
        }
    }
    let (impl_generics, ty_generics, where_clause) = generics.split_for_impl();
    let enum_ty = quote!(#name #ty_generics);
    let address_free = expand_address_free(&enum_ty, &generics, held.into_iter(), &p);
    let variant_tags = data.variants.iter().map(|variant| &variant.ident);
    let count = data.variants.len();

    let drop_msg = format!("ShmLayout: `{name}` needs drop; shared-memory types are never dropped");
    let align_msg = format!("ShmLayout: `{name}` is aligned to more than the block allocator's MAX_ALIGN");
    let zero_msg = format!("ShmLayout: no variant of `{name}` has the tag 0, so zeroed memory would hold no value");
    // A non-generic enum is checked once here. A generic one cannot name its
    // parameters in a constant: its fields' bounds keep it within the
    // alignment and without drop glue, and a `Drop` impl clashes with the
    // blanket impl below.
    let checks = if generic {
        quote! {
            trait __MustNotImplDrop {}
            #[allow(drop_bounds)]
            impl<__T: #core::ops::Drop> __MustNotImplDrop for __T {}
            impl #impl_generics __MustNotImplDrop for #enum_ty #where_clause {}
        }
    } else {
        quote! {
            #core::assert!(!#core::mem::needs_drop::<#enum_ty>(), #drop_msg);
            #core::assert!(#core::mem::align_of::<#enum_ty>() <= #p::MAX_ALIGN, #align_msg);
        }
    };

    Ok(quote! {
        #[allow(non_snake_case)]
        extern crate yanet_sdk as #sdk;
        #[allow(non_snake_case)]
        extern crate core as #core;

        #[allow(dead_code)]
        const _: () = {
            // The enum's tag alone, with its discriminants.
            #tag_repr
            #[derive(Clone, Copy)]
            enum __Tag { #(#tags),* }

            fn __field_is_shm_layout<T: #p::ShmLayout>() {}
            fn __fields #impl_generics () #where_clause {
                #(#bounds)*
            }
            #checks
            const __TAGS: [u64; #count] = [#(__Tag::#variant_tags as u64),*];
            let mut idx = 0;
            while idx < #count && __TAGS[idx] != 0 {
                idx += 1;
            }
            #core::assert!(idx < #count, #zero_msg);
        };

        // SAFETY: a repr(C) enum whose fields implement ShmLayout under
        // these bounds, or a fieldless enum with a primitive representation,
        // which is its tag alone, with no Drop implementation (checked
        // above). Its
        // fields accept every bit pattern their layouts accept and align to
        // at most 64, so the enum does too. Its tag is valid for every value
        // its producers write, which are the variants' tags, and for zero
        // (asserted above). Padding is never accessed as data.
        unsafe impl #impl_generics #p::ShmLayout for #enum_ty #where_clause {}

        #address_free
    })
}
